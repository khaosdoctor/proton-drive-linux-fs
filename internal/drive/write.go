package drive

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
	proton "github.com/henrybear327/go-proton-api"
)

// CreateDir creates a new folder named name under parent and returns it, so the caller can add
// it to a cached listing instead of re-listing the parent.
func (c *Client) CreateDir(ctx context.Context, parent *Node, name string) (*Node, error) {
	parentKR, err := parent.Keyring()
	if err != nil {
		return nil, err
	}

	nodeKey, nodePassphrase, nodePassphraseSig, err := generateNodeKeys(parentKR, c.signKR)
	if err != nil {
		return nil, err
	}

	req := proton.CreateFolderReq{
		ParentLinkID:            parent.Link.LinkID,
		SignatureAddress:        c.signEmail,
		NodeKey:                 nodeKey,
		NodePassphrase:          nodePassphrase,
		NodePassphraseSignature: nodePassphraseSig,
	}

	if err := req.SetName(name, c.signKR, parentKR); err != nil {
		return nil, err
	}

	parentHashKey, err := parent.Link.GetHashKey(parentKR, c.addrKR)
	if err != nil {
		return nil, err
	}

	if err := req.SetHash(name, parentHashKey); err != nil {
		return nil, err
	}

	folderKR, err := unlockNodeKR(parentKR, c.signKR, nodeKey, nodePassphrase, nodePassphraseSig)
	if err != nil {
		return nil, err
	}

	if err := req.SetNodeHashKey(folderKR); err != nil {
		return nil, err
	}

	res, err := c.api.CreateFolder(ctx, c.shareID, req)
	if err != nil {
		return nil, err
	}

	return c.fetchNode(ctx, res.ID, parent)
}

// moveLinkReq is the PUT .../links/{id}/move payload, matching WebClients' baseRequestBody
// exactly (packages/drive-store/store/_links/useLinksActions.ts, getMoveLinkData) as sent by
// packages/shared/lib/api/drive/share.ts queryMoveLink, typed as MoveLink in
// packages/shared/lib/interfaces/drive/link.ts. Those five fields are the whole schema; go-proton-
// api's own MoveLinkReq (link_file_types.go) additionally carries OriginalHash and
// SignatureAddress, which have no place in the current API -- sending OriginalHash empty (it's
// never populated) is exactly the "This value should not be blank" (Code=2000) the API rejects
// every move/rename with. NewShareID/ContentHash (cross-share moves, photos) aren't in the
// struct: this client never sets them.
//
// WebClients also conditionally adds NodePassphraseSignature + SignatureEmail when the moved
// link's own signatures show it needs re-verification (an anonymously-uploaded or externally-
// signed node, requestBody's case 2/3). This client only ever moves nodes under its own
// account, so that case doesn't arise in practice.
// ponytail: omitted re-sign path (case 2/3); add NodePassphraseSignature/SignatureEmail here,
// re-signed with c.signKR, if this fs ever moves nodes it didn't create/own.
type moveLinkReq struct {
	Name               string
	Hash               string
	ParentLinkID       string
	NodePassphrase     string
	NameSignatureEmail string
}

// Move relocates and/or renames n from oldParent to newParent as newName, and returns n as it
// now exists there: same link, new name, and a passphrase re-encrypted to the new parent, so a
// caller can move the entry between two cached listings without re-listing either.
func (c *Client) Move(ctx context.Context, n *Node, oldParent, newParent *Node, newName string) (*Node, error) {
	oldParentKR, err := oldParent.Keyring()
	if err != nil {
		return nil, err
	}

	newParentKR, err := newParent.Keyring()
	if err != nil {
		return nil, err
	}

	// SetName/SetHash do the crypto (encrypt the new name, hash it under the new parent's hash
	// key); go-proton-api's own MoveLinkReq is used only as a place to call them, its request is
	// never sent.
	req := proton.MoveLinkReq{
		ParentLinkID: newParent.Link.LinkID,
	}

	if err := req.SetName(newName, c.signKR, newParentKR); err != nil {
		return nil, err
	}

	newParentHashKey, err := newParent.Link.GetHashKey(newParentKR, c.addrKR)
	if err != nil {
		return nil, err
	}

	if err := req.SetHash(newName, newParentHashKey); err != nil {
		return nil, err
	}

	nodePassphrase, err := reencryptPassphrase(oldParentKR, newParentKR, n.Link.NodePassphrase)
	if err != nil {
		return nil, err
	}

	body := moveLinkReq{
		Name:               req.Name,
		Hash:               req.Hash,
		ParentLinkID:       req.ParentLinkID,
		NodePassphrase:     nodePassphrase,
		NameSignatureEmail: c.signEmail,
	}

	if err := c.putJSON(ctx, "/drive/shares/"+c.shareID+"/links/"+n.Link.LinkID+"/move", body); err != nil {
		return nil, err
	}

	link := n.Link
	link.Name = req.Name
	link.Hash = req.Hash
	link.ParentLinkID = req.ParentLinkID
	link.NodePassphrase = nodePassphrase

	moved := c.newNode(link, newName, newParentKR)
	moved.inheritAttrs(n)

	return moved, nil
}

// Trash moves n (a file or folder) into the trash. Proton trashes non-empty folders
// recursively, so callers may pass a directory Node with children.
func (c *Client) Trash(ctx context.Context, parent *Node, n *Node) error {
	return c.api.TrashChildren(ctx, c.shareID, parent.Link.LinkID, n.Link.LinkID)
}

// Upload streams r as a new file under parent (existing == nil) or as a new revision of
// existing, in blockSize plaintext chunks: each chunk is encrypted, signed, checked against the
// draft's verification code and uploaded as one block, then the revision is committed with a
// signed manifest and XAttr metadata (size, modTime, block sizes and SHA-1). On any failure after
// the draft was created, the draft is best-effort deleted.
//
// This is the upload flow of Proton's Drive SDK (github.com/ProtonDriveApps/sdk,
// js/src/internal/upload: apiService.ts, manager.ts, streamUploader.ts, blockVerifier.ts), which
// replaced the share-based one go-proton-api implements. Proton turned the old one off on
// 2026-12-08: POST /drive/blocks without a block Verifier answers 400 Code 2000, "You are using
// an outdated version of the app". The differences, all on the wire (the PGP crypto is the same):
//
//   - drafts live under the volume, not the share: POST drive/v2/volumes/{vid}/files for a new
//     file, POST drive/v2/volumes/{vid}/files/{lid}/revisions with the CurrentRevisionID it
//     supersedes for a new revision;
//   - GET drive/v2/volumes/{vid}/links/{lid}/revisions/{rid}/verification hands out a
//     VerificationCode and the content key packet; every block carries Verifier.Token, the code
//     XORed with the first bytes of the block's ciphertext, and the client first decrypts the
//     block with that content key to catch a corrupt encryption before it is stored;
//   - POST drive/blocks names the VolumeID instead of the ShareID;
//   - the commit is PUT drive/v2/volumes/{vid}/files/{lid}/revisions/{rid}, and the XAttr carries
//     the plaintext SHA-1 under Common.Digests.
//
// The committed link is read back and returned, so the caller can patch it into a cached listing
// rather than re-list the parent folder. A nil node with a nil error means the upload itself
// succeeded but the read-back did not; the caller has to expire its listing instead.
func (c *Client) Upload(ctx context.Context, parent *Node, name string, existing *Node, r io.Reader, size int64, modTime time.Time) (*Node, error) {
	t := c.begin(name, "upload", size)
	var uploadErr error
	defer func() { c.end(t, uploadErr) }()

	d, err := c.createDraft(ctx, parent, name, existing, size)
	if err != nil {
		uploadErr = err
		return nil, err
	}

	if err := c.loadVerification(ctx, d); err != nil {
		uploadErr = err
		c.deleteDraft(ctx, d)
		return nil, err
	}

	blocks, err := c.uploadBlocks(ctx, d, r, t)
	if err != nil {
		uploadErr = err
		c.deleteDraft(ctx, d)
		return nil, err
	}

	if err := c.commitRevision(ctx, d, blocks, size, modTime); err != nil {
		uploadErr = err
		c.deleteDraft(ctx, d)
		return nil, err
	}

	uploaded, err := c.fetchNode(ctx, d.linkID, parent)
	if err != nil {
		slog.Warn("reading back uploaded link failed", "link", d.linkID, "path", name, "err", err)
		return nil, nil
	}

	return uploaded, nil
}

// revisionDraft is an uncommitted revision Upload is filling: a new file's first revision
// (newFile) or a new revision of an existing file, plus the keys its blocks are encrypted and
// verified with.
type revisionDraft struct {
	linkID, revisionID string
	newFile            bool

	nodeKR     *crypto.KeyRing
	sessionKey *crypto.SessionKey

	// verificationCode and verificationKey come from the draft's verification endpoint (see
	// loadVerification); verifyBlock uses them for each block's Verifier token.
	verificationCode []byte
	verificationKey  *crypto.SessionKey
}

// createFileReq is the POST drive/v2/volumes/{vid}/files payload: the SDK's createDraft
// (apiService.ts) and C#'s FileCreationRequest.
type createFileReq struct {
	ParentLinkID              string
	Name                      string
	Hash                      string
	MIMEType                  string
	NodeKey                   string
	NodePassphrase            string
	NodePassphraseSignature   string
	ContentKeyPacket          string
	ContentKeyPacketSignature string
	SignatureAddress          string
	IntendedUploadSize        *int64
}

type createFileRes struct {
	File struct {
		ID         string
		RevisionID string
	}
}

// createRevisionReq is the POST drive/v2/volumes/{vid}/files/{lid}/revisions payload: the SDK's
// createDraftRevision and C#'s RevisionCreationRequest.
type createRevisionReq struct {
	CurrentRevisionID  string
	IntendedUploadSize *int64
}

type createRevisionRes struct {
	Revision struct {
		ID string
	}
}

// intendedUploadSize is the draft's IntendedUploadSize: the size rounded down to 100 kB, or nil
// below that. The SDK sends it so Proton can refuse an upload that will not fit the quota before
// any block moves, and rounds it because the client should not reveal the exact plaintext size.
func intendedUploadSize(size int64) *int64 {
	const precision = 100_000
	if size <= precision {
		return nil
	}
	rounded := size / precision * precision
	return &rounded
}

// createDraft creates a fresh file (existing == nil) or a new revision on an existing file and
// returns the draft with the keyring and content session key its blocks are encrypted with.
func (c *Client) createDraft(ctx context.Context, parent *Node, name string, existing *Node, size int64) (*revisionDraft, error) {
	if existing == nil {
		return c.createFile(ctx, parent, name, size)
	}

	nodeKR, err := existing.Keyring()
	if err != nil {
		return nil, err
	}

	// The new revision has to name the one it supersedes, and a cached node may predate another
	// client's save: read the link fresh, as the SDK reads the node before createDraftRevision.
	link, err := c.api.GetLink(ctx, c.shareID, existing.Link.LinkID)
	if err != nil {
		return nil, err
	}
	if link.FileProperties == nil || link.FileProperties.ActiveRevision.ID == "" {
		return nil, fmt.Errorf("uploading a new revision of %q: the file has no active revision", name)
	}

	sessionKey, err := link.GetSessionKey(nodeKR)
	if err != nil {
		return nil, err
	}

	var res createRevisionRes
	req := createRevisionReq{
		CurrentRevisionID:  link.FileProperties.ActiveRevision.ID,
		IntendedUploadSize: intendedUploadSize(size),
	}
	if err := c.doJSON(ctx, http.MethodPost, "/drive/v2/volumes/"+c.volumeID+"/files/"+link.LinkID+"/revisions", req, &res); err != nil {
		return nil, err
	}

	return &revisionDraft{linkID: link.LinkID, revisionID: res.Revision.ID, nodeKR: nodeKR, sessionKey: sessionKey}, nil
}

// createFile creates a new, empty file (an initial draft revision) under parent and returns the
// draft with the keys needed to upload its content.
func (c *Client) createFile(ctx context.Context, parent *Node, name string, size int64) (*revisionDraft, error) {
	parentKR, err := parent.Keyring()
	if err != nil {
		return nil, err
	}

	nodeKey, nodePassphrase, nodePassphraseSig, err := generateNodeKeys(parentKR, c.signKR)
	if err != nil {
		return nil, err
	}

	nodeKR, err := unlockNodeKR(parentKR, c.signKR, nodeKey, nodePassphrase, nodePassphraseSig)
	if err != nil {
		return nil, err
	}

	// go-proton-api's CreateFileReq does the crypto (content key packet and its signature, name,
	// name hash) and is never sent itself: its endpoint is the share-based one Proton retired.
	calc := proton.CreateFileReq{}

	sessionKey, err := calc.SetContentKeyPacketAndSignature(nodeKR)
	if err != nil {
		return nil, err
	}

	if err := calc.SetName(name, c.signKR, parentKR); err != nil {
		return nil, err
	}

	parentHashKey, err := parent.Link.GetHashKey(parentKR, c.addrKR)
	if err != nil {
		return nil, err
	}

	if err := calc.SetHash(name, parentHashKey); err != nil {
		return nil, err
	}

	req := createFileReq{
		ParentLinkID:              parent.Link.LinkID,
		Name:                      calc.Name,
		Hash:                      calc.Hash,
		MIMEType:                  mimeTypeFor(name),
		NodeKey:                   nodeKey,
		NodePassphrase:            nodePassphrase,
		NodePassphraseSignature:   nodePassphraseSig,
		ContentKeyPacket:          calc.ContentKeyPacket,
		ContentKeyPacketSignature: calc.ContentKeyPacketSignature,
		SignatureAddress:          c.signEmail,
		IntendedUploadSize:        intendedUploadSize(size),
	}

	// ponytail: no ClientUID, so a draft a crashed upload left behind is never recognized as our
	// own and deleted on the next try (the SDK's handleConflictError); the name then fails with
	// 2500 until that draft is removed, as it did with the old flow.
	var res createFileRes
	if err := c.doJSON(ctx, http.MethodPost, "/drive/v2/volumes/"+c.volumeID+"/files", req, &res); err != nil {
		return nil, err
	}

	return &revisionDraft{linkID: res.File.ID, revisionID: res.File.RevisionID, newFile: true, nodeKR: nodeKR, sessionKey: sessionKey}, nil
}

type verificationRes struct {
	VerificationCode string
	ContentKeyPacket string
}

// loadVerification fetches the draft's block verification data: the VerificationCode every
// block's token is derived from, and the content key packet as the server stores it. That packet
// has to decrypt under the node key to the session key the blocks are encrypted with; the SDK
// (BlockVerifier.loadVerificationData) then decrypts each block with it, which catches a block
// encrypted with any other key before it is stored.
func (c *Client) loadVerification(ctx context.Context, d *revisionDraft) error {
	var res verificationRes
	path := "/drive/v2/volumes/" + c.volumeID + "/links/" + d.linkID + "/revisions/" + d.revisionID + "/verification"
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &res); err != nil {
		return err
	}

	code, err := base64.StdEncoding.DecodeString(res.VerificationCode)
	if err != nil {
		return fmt.Errorf("decoding verification code: %w", err)
	}

	packet, err := base64.StdEncoding.DecodeString(res.ContentKeyPacket)
	if err != nil {
		return fmt.Errorf("decoding verification content key packet: %w", err)
	}

	key, err := d.nodeKR.DecryptSessionKey(packet)
	if err != nil {
		return fmt.Errorf("decrypting verification content key packet: %w", err)
	}

	d.verificationCode = code
	d.verificationKey = key
	return nil
}

// verificationToken is a block's Verifier.Token: the draft's verification code XORed with the
// first len(code) bytes of the block's ciphertext, zero-padded when the block is shorter (the
// SDK's cryptoService.verifyBlock, C#'s VerificationToken.Create).
func verificationToken(code, encrypted []byte) []byte {
	token := make([]byte, len(code))
	for i, b := range code {
		if i < len(encrypted) {
			b ^= encrypted[i]
		}
		token[i] = b
	}
	return token
}

// verifyBlock decrypts encrypted with the verification content key and checks it against plain,
// then returns the block's verification token. A mismatch means the encryption went wrong (bad
// memory, a wrong key), and the block must not be stored.
func (d *revisionDraft) verifyBlock(plain, encrypted []byte) ([]byte, error) {
	dec, err := d.verificationKey.Decrypt(encrypted)
	if err != nil {
		return nil, fmt.Errorf("verifying block: %w", err)
	}
	if !bytes.Equal(dec.GetBinary(), plain) {
		return nil, errors.New("verifying block: decrypted content does not match")
	}
	return verificationToken(d.verificationCode, encrypted), nil
}

// uploadedBlocks is what the commit needs from the uploaded blocks: their plaintext sizes and the
// raw sha256 digests of their ciphertext, in upload order, and the SHA-1 of the whole plaintext.
type uploadedBlocks struct {
	sizes  []int64
	hashes [][]byte
	sha1   string
}

// uploadBlocks reads r in blockSize plaintext chunks, uploading each as one encrypted, signed and
// verified block. t.Add reports progress as each block is stored.
func (c *Client) uploadBlocks(ctx context.Context, d *revisionDraft, r io.Reader, t *Transfer) (uploadedBlocks, error) {
	var (
		out   uploadedBlocks
		sum   = sha1.New()
		buf   = make([]byte, blockSize)
		index = 1
	)

	for {
		n, readErr := io.ReadFull(r, buf)
		if n > 0 {
			sum.Write(buf[:n])

			hash, err := c.uploadBlock(ctx, d, index, buf[:n])
			if err != nil {
				return uploadedBlocks{}, err
			}

			out.sizes = append(out.sizes, int64(n))
			out.hashes = append(out.hashes, hash)
			t.Add(int64(n))
			index++
		}

		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			out.sha1 = hex.EncodeToString(sum.Sum(nil))
			return out, nil
		}
		if readErr != nil {
			return uploadedBlocks{}, readErr
		}
	}
}

// blockUploadReq is the POST drive/blocks payload: C#'s BlockUploadPreparationRequest. The JS SDK
// leaves out the deprecated Size and Hash; C# and proton-drive-rs still send them.
type blockUploadReq struct {
	AddressID     string
	VolumeID      string
	LinkID        string
	RevisionID    string
	BlockList     []blockUploadInfo
	ThumbnailList []struct{}
}

type blockUploadInfo struct {
	Index        int
	Size         int64
	EncSignature string
	Hash         string
	Verifier     blockVerifier
}

type blockVerifier struct {
	Token string
}

type blockUploadRes struct {
	UploadLinks []struct {
		Token   string
		BareURL string
	}
}

// uploadBlock encrypts, signs, verifies and uploads one plaintext chunk as block index, returning
// the raw (non-armored) sha256 digest of the encrypted block.
func (c *Client) uploadBlock(ctx context.Context, d *revisionDraft, index int, chunk []byte) ([]byte, error) {
	plain := crypto.NewPlainMessage(chunk)

	encrypted, err := d.sessionKey.Encrypt(plain)
	if err != nil {
		return nil, err
	}

	token, err := d.verifyBlock(chunk, encrypted)
	if err != nil {
		return nil, err
	}

	sig, err := c.signKR.SignDetachedEncrypted(plain, d.nodeKR)
	if err != nil {
		return nil, err
	}

	sigArmored, err := sig.GetArmored()
	if err != nil {
		return nil, err
	}

	sum := sha256.Sum256(encrypted)

	req := blockUploadReq{
		AddressID:  c.addressID,
		VolumeID:   c.volumeID,
		LinkID:     d.linkID,
		RevisionID: d.revisionID,
		BlockList: []blockUploadInfo{{
			Index:        index,
			Size:         int64(len(encrypted)),
			EncSignature: sigArmored,
			Hash:         base64.StdEncoding.EncodeToString(sum[:]),
			Verifier:     blockVerifier{Token: base64.StdEncoding.EncodeToString(token)},
		}},
		ThumbnailList: []struct{}{},
	}

	var res blockUploadRes
	if err := c.doJSON(ctx, http.MethodPost, "/drive/blocks", req, &res); err != nil {
		return nil, err
	}
	if len(res.UploadLinks) != 1 {
		return nil, errors.New("unexpected number of block upload links")
	}

	if err := c.api.UploadBlock(ctx, res.UploadLinks[0].BareURL, res.UploadLinks[0].Token, bytes.NewReader(encrypted)); err != nil {
		return nil, err
	}

	return sum[:], nil
}

// commitRevisionReq is the PUT drive/v2/volumes/{vid}/files/{lid}/revisions/{rid} payload: the
// SDK's commitDraftRevision and C#'s RevisionUpdateRequest. ChecksumVerified would claim the
// caller checked the SHA-1 against one it knew beforehand; this client has none to check.
type commitRevisionReq struct {
	ManifestSignature string
	SignatureAddress  string
	XAttr             string
	ChecksumVerified  bool
}

// commitRevision signs the block manifest and commits the revision with its XAttr metadata.
func (c *Client) commitRevision(ctx context.Context, d *revisionDraft, blocks uploadedBlocks, size int64, modTime time.Time) error {
	manifest := blockManifest(blocks.hashes)

	sig, err := c.signKR.SignDetached(crypto.NewPlainMessage(manifest))
	if err != nil {
		return err
	}

	sigArmored, err := sig.GetArmored()
	if err != nil {
		return err
	}

	// go-proton-api's CommitRevisionReq only encrypts and signs the XAttr here.
	calc := proton.CommitRevisionReq{}
	xattr := proton.RevisionXAttrCommon{
		ModificationTime: modTime.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		Size:             size,
		BlockSizes:       blocks.sizes,
		Digests:          map[string]string{"SHA1": blocks.sha1},
	}
	if err := calc.SetEncXAttrString(c.signKR, d.nodeKR, &xattr); err != nil {
		return err
	}

	req := commitRevisionReq{
		ManifestSignature: sigArmored,
		SignatureAddress:  c.signEmail,
		XAttr:             calc.XAttr,
	}

	path := "/drive/v2/volumes/" + c.volumeID + "/files/" + d.linkID + "/revisions/" + d.revisionID
	commitErr := c.doJSON(ctx, http.MethodPut, path, req, nil)
	if commitErr == nil {
		return nil
	}

	// A commit can land and its answer still get lost (a timeout, a dropped connection): the SDK
	// (manager.commitDraft) then checks whether the revision went live before calling it failed,
	// so the caller does not delete a draft that is in fact the file's current content.
	link, err := c.api.GetLink(ctx, c.shareID, d.linkID)
	if err == nil && link.State == proton.LinkStateActive && link.FileProperties != nil && link.FileProperties.ActiveRevision.ID == d.revisionID {
		slog.Warn("revision commit failed, but the revision was committed", "link", d.linkID, "err", commitErr)
		return nil
	}
	return commitErr
}

type deleteLinksReq struct {
	LinkIDs []string
}

type deleteLinksRes struct {
	Responses []struct {
		LinkID   string
		Response proton.APIError
	}
}

// deleteDraft best-effort discards a draft that failed partway through Upload, so it does not
// linger: a new file's whole draft link, or just the draft revision of an existing file.
func (c *Client) deleteDraft(ctx context.Context, d *revisionDraft) {
	// The upload's own ctx may be what ended it; the cleanup still deserves a few seconds.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	if !d.newFile {
		path := "/drive/v2/volumes/" + c.volumeID + "/files/" + d.linkID + "/revisions/" + d.revisionID
		if err := c.doJSON(ctx, http.MethodDelete, path, nil, nil); err != nil {
			slog.Warn("cleanup after failed upload failed", "link", d.linkID, "revision", d.revisionID, "err", err)
		}
		return
	}

	var res deleteLinksRes
	if err := c.doJSON(ctx, http.MethodPost, "/drive/v2/volumes/"+c.volumeID+"/delete_multiple", deleteLinksReq{LinkIDs: []string{d.linkID}}, &res); err != nil {
		slog.Warn("cleanup after failed upload failed", "link", d.linkID, "err", err)
		return
	}
	for _, r := range res.Responses {
		if r.Response.Code != proton.SuccessCode {
			slog.Warn("cleanup after failed upload failed", "link", d.linkID, "code", r.Response.Code, "err", r.Response.Message)
		}
	}
}

// blockManifest concatenates block digests in upload order to build the plaintext that gets
// signed as CommitRevisionReq.ManifestSignature.
func blockManifest(hashes [][]byte) []byte {
	var out []byte
	for _, h := range hashes {
		out = append(out, h...)
	}
	return out
}

// mimeTypeFor guesses a MIME type from name's extension, falling back to a generic binary type.
func mimeTypeFor(name string) string {
	if t := mime.TypeByExtension(path.Ext(name)); t != "" {
		return t
	}
	return "application/octet-stream"
}
