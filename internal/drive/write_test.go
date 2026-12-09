package drive

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/ProtonMail/gopenpgp/v2/helper"
)

func TestBlockManifest(t *testing.T) {
	tests := []struct {
		name   string
		hashes [][]byte
		want   []byte
	}{
		{name: "no blocks", hashes: nil, want: nil},
		{name: "one block", hashes: [][]byte{{1, 2, 3}}, want: []byte{1, 2, 3}},
		{
			name:   "concatenates in order",
			hashes: [][]byte{{1, 2}, {3, 4}, {5}},
			want:   []byte{1, 2, 3, 4, 5},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := blockManifest(tt.hashes)
			if !bytes.Equal(got, tt.want) {
				t.Errorf("blockManifest(%v) = %v, want %v", tt.hashes, got, tt.want)
			}
		})
	}
}

func TestVerificationToken(t *testing.T) {
	code := []byte{0xff, 0x0f, 0xf0, 0xaa}

	got := verificationToken(code, []byte{0x0f, 0x0f, 0x0f, 0x0f, 0x99})
	if want := []byte{0xf0, 0x00, 0xff, 0xa5}; !bytes.Equal(got, want) {
		t.Errorf("token = %x, want %x", got, want)
	}

	// A block shorter than the code counts as zero-padded: the code shows through unchanged.
	got = verificationToken(code, []byte{0x0f})
	if want := []byte{0xf0, 0x0f, 0xf0, 0xaa}; !bytes.Equal(got, want) {
		t.Errorf("short-block token = %x, want %x", got, want)
	}
}

func TestIntendedUploadSize(t *testing.T) {
	tests := []struct {
		size int64
		want *int64
	}{
		{size: 0, want: nil},
		{size: 100_000, want: nil},
		{size: 100_001, want: ptr(int64(100_000))},
		{size: 4_299_999, want: ptr(int64(4_200_000))},
	}

	for _, tt := range tests {
		got := intendedUploadSize(tt.size)
		switch {
		case tt.want == nil && got != nil:
			t.Errorf("intendedUploadSize(%d) = %d, want nil", tt.size, *got)
		case tt.want != nil && (got == nil || *got != *tt.want):
			t.Errorf("intendedUploadSize(%d) = %v, want %d", tt.size, got, *tt.want)
		}
	}
}

func ptr[T any](v T) *T { return &v }

// TestBlockUploadReqJSON pins the POST drive/blocks shape the SDK flow needs: the volume, not the
// share, and a Verifier token on every block. Without the Verifier Proton answers 400 Code 2000,
// "You are using an outdated version of the app".
func TestBlockUploadReqJSON(t *testing.T) {
	req := blockUploadReq{
		AddressID:  "addr",
		VolumeID:   "vol",
		LinkID:     "link",
		RevisionID: "rev",
		BlockList: []blockUploadInfo{{
			Index: 1, Size: 10, EncSignature: "sig", Hash: "hash",
			Verifier: blockVerifier{Token: "tok"},
		}},
		ThumbnailList: []struct{}{},
	}

	data, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}

	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}

	for _, key := range []string{"AddressID", "VolumeID", "LinkID", "RevisionID", "BlockList", "ThumbnailList"} {
		if _, ok := got[key]; !ok {
			t.Errorf("missing %q: %s", key, data)
		}
	}
	if _, ok := got["ShareID"]; ok {
		t.Errorf("carries ShareID, which the volume-based flow does not send: %s", data)
	}
	if thumbs, _ := got["ThumbnailList"].([]any); thumbs == nil {
		t.Errorf("ThumbnailList must be an empty list, not null: %s", data)
	}

	block := got["BlockList"].([]any)[0].(map[string]any)
	verifier, _ := block["Verifier"].(map[string]any)
	if verifier["Token"] != "tok" {
		t.Errorf("block Verifier.Token = %v, want tok: %s", verifier["Token"], data)
	}
}

// TestVerifyBlock checks the pre-upload decrypt check: a block encrypted with the draft's content
// key passes and yields its token, one encrypted with any other key or damaged after encryption
// does not.
func TestVerifyBlock(t *testing.T) {
	key, err := crypto.GenerateSessionKey()
	if err != nil {
		t.Fatal(err)
	}
	other, err := crypto.GenerateSessionKey()
	if err != nil {
		t.Fatal(err)
	}

	plain := []byte("hello, drive")
	encrypted, err := key.Encrypt(crypto.NewPlainMessage(plain))
	if err != nil {
		t.Fatal(err)
	}

	d := &revisionDraft{verificationKey: key, verificationCode: bytes.Repeat([]byte{0x5a}, 32)}

	token, err := d.verifyBlock(plain, encrypted)
	if err != nil {
		t.Fatalf("verifyBlock: %v", err)
	}
	if want := verificationToken(d.verificationCode, encrypted); !bytes.Equal(token, want) {
		t.Errorf("token = %x, want %x", token, want)
	}

	if _, err := d.verifyBlock([]byte("something else"), encrypted); err == nil {
		t.Error("verifyBlock accepted a block whose content does not match")
	}

	foreign, err := other.Encrypt(crypto.NewPlainMessage(plain))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.verifyBlock(plain, foreign); err == nil {
		t.Error("verifyBlock accepted a block encrypted with another key")
	}

	damaged := bytes.Clone(encrypted)
	damaged[len(damaged)-1] ^= 0xff
	if _, err := d.verifyBlock(plain, damaged); err == nil {
		t.Error("verifyBlock accepted a damaged block")
	}
}

// TestLoadVerification serves a draft's verification data and checks that loadVerification asks
// the volume-based endpoint for it and unlocks the content key packet with the node key.
func TestLoadVerification(t *testing.T) {
	armored, err := helper.GenerateKey("test", "test@example.com", []byte("pass"), "x25519", 0)
	if err != nil {
		t.Fatal(err)
	}
	locked, err := crypto.NewKeyFromArmored(armored)
	if err != nil {
		t.Fatal(err)
	}
	unlocked, err := locked.Unlock([]byte("pass"))
	if err != nil {
		t.Fatal(err)
	}
	nodeKR, err := crypto.NewKeyRing(unlocked)
	if err != nil {
		t.Fatal(err)
	}

	sessionKey, err := crypto.GenerateSessionKey()
	if err != nil {
		t.Fatal(err)
	}
	packet, err := nodeKR.EncryptSessionKey(sessionKey)
	if err != nil {
		t.Fatal(err)
	}
	code := bytes.Repeat([]byte{7}, 32)

	var gotMethod, gotPath string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		_ = json.NewEncoder(w).Encode(map[string]any{
			"Code":             1000,
			"VerificationCode": base64.StdEncoding.EncodeToString(code),
			"ContentKeyPacket": base64.StdEncoding.EncodeToString(packet),
		})
	}))
	defer server.Close()

	c := &Client{
		apiURL:      server.URL,
		volumeID:    "vol",
		tokenSource: func() (string, string) { return "uid", "access" },
	}
	d := &revisionDraft{linkID: "link", revisionID: "rev", nodeKR: nodeKR}

	if err := c.loadVerification(context.Background(), d); err != nil {
		t.Fatalf("loadVerification: %v", err)
	}
	if gotMethod != http.MethodGet || gotPath != "/drive/v2/volumes/vol/links/link/revisions/rev/verification" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if !bytes.Equal(d.verificationCode, code) {
		t.Errorf("verification code = %x, want %x", d.verificationCode, code)
	}
	if d.verificationKey == nil || !bytes.Equal(d.verificationKey.Key, sessionKey.Key) {
		t.Error("verification key is not the session key the packet carries")
	}
}

// TestDoJSONDecodes checks doJSON's POST: the body goes out as JSON and a 2xx answer is decoded.
func TestDoJSONDecodes(t *testing.T) {
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("request = %s with Content-Type %q", r.Method, r.Header.Get("Content-Type"))
		}
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_, _ = w.Write([]byte(`{"Code":1000,"Revision":{"ID":"rev-2"}}`))
	}))
	defer server.Close()

	c := &Client{apiURL: server.URL, tokenSource: func() (string, string) { return "uid", "access" }}

	var res createRevisionRes
	err := c.doJSON(context.Background(), http.MethodPost, "/drive/v2/volumes/v/files/l/revisions", createRevisionReq{CurrentRevisionID: "rev-1"}, &res)
	if err != nil {
		t.Fatalf("doJSON: %v", err)
	}
	if res.Revision.ID != "rev-2" {
		t.Errorf("decoded revision ID = %q, want rev-2", res.Revision.ID)
	}
	if gotBody["CurrentRevisionID"] != "rev-1" {
		t.Errorf("sent body = %v", gotBody)
	}
	if v, ok := gotBody["IntendedUploadSize"]; !ok || v != nil {
		t.Errorf("IntendedUploadSize = %v (present %v), want null", v, ok)
	}
}

// draftServer fakes the draft endpoints: file and revision creation answer with conflict (a 2500
// carrying it as Details) until a delete clears it, and the link metadata reports the conflicting
// draft as created at draftCreated.
type draftServer struct {
	t            *testing.T
	conflict     map[string]any
	conflicts    int // how many more creations conflict; -1: every one
	draftCreated time.Time

	creates, deletes []string
}

func (s *draftServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && (r.URL.Path == "/drive/v2/volumes/vol/files" || r.URL.Path == "/drive/v2/volumes/vol/files/file/revisions"):
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["ClientUID"] != "uid" {
			s.t.Errorf("draft creation sent ClientUID %v, want uid", body["ClientUID"])
		}
		s.creates = append(s.creates, r.URL.Path)
		if s.conflicts != 0 {
			if s.conflicts > 0 {
				s.conflicts--
			}
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{"Code": 2500, "Error": "A file or folder with that name already exists", "Details": s.conflict})
			return
		}
		_, _ = w.Write([]byte(`{"Code":1000,"File":{"ID":"new-link","RevisionID":"new-rev"},"Revision":{"ID":"new-rev"}}`))
	case r.Method == http.MethodPost && r.URL.Path == "/drive/v2/volumes/vol/links":
		_ = json.NewEncoder(w).Encode(map[string]any{"Code": 1000, "Links": []any{
			map[string]any{"Link": map[string]any{"LinkID": "stale", "State": 0, "CreateTime": s.draftCreated.Unix()}},
		}})
	case r.Method == http.MethodPost && r.URL.Path == "/drive/v2/volumes/vol/delete_multiple":
		var body deleteLinksReq
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.deletes = append(s.deletes, body.LinkIDs...)
		_, _ = w.Write([]byte(`{"Code":1001,"Responses":[{"LinkID":"stale","Response":{"Code":1000}}]}`))
	case r.Method == http.MethodDelete && r.URL.Path == "/drive/v2/volumes/vol/files/file/revisions/draft-rev":
		s.deletes = append(s.deletes, "draft-rev")
		_, _ = w.Write([]byte(`{"Code":1000}`))
	default:
		s.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestPostFileDraftClearsStaleDrafts(t *testing.T) {
	draft := func(owner string) map[string]any {
		return map[string]any{"ConflictLinkID": "stale", "ConflictRevisionID": nil, "ConflictDraftRevisionID": "draft-rev", "ConflictDraftClientUID": owner}
	}

	tests := []struct {
		name        string
		conflict    map[string]any
		conflicts   int
		age         time.Duration
		wantDeleted bool
		wantErr     bool
	}{
		{name: "this client's draft", conflict: draft("uid"), conflicts: 1, wantDeleted: true},
		{name: "old unattributed draft", conflict: draft(""), conflicts: 1, age: 2 * time.Hour, wantDeleted: true},
		{name: "recent unattributed draft", conflict: draft(""), conflicts: 1, age: 10 * time.Minute, wantErr: true},
		{name: "another client's draft", conflict: draft("someone-else"), conflicts: 1, age: 2 * time.Hour, wantErr: true},
		{
			name:      "committed file",
			conflict:  map[string]any{"ConflictLinkID": "stale", "ConflictRevisionID": "rev", "ConflictDraftRevisionID": nil, "ConflictDraftClientUID": nil},
			conflicts: 1, age: 2 * time.Hour, wantErr: true,
		},
		{name: "keeps conflicting", conflict: draft("uid"), conflicts: -1, wantDeleted: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &draftServer{t: t, conflict: tt.conflict, conflicts: tt.conflicts, draftCreated: time.Now().Add(-tt.age)}
			server := httptest.NewServer(s)
			defer server.Close()

			c := &Client{apiURL: server.URL, volumeID: "vol", tokenSource: func() (string, string) { return "uid", "access" }}
			res, err := c.postFileDraft(context.Background(), "a.txt", createFileReq{ClientUID: c.clientUID()})

			if deleted := len(s.deletes) > 0; deleted != tt.wantDeleted {
				t.Errorf("deleted %v, want deleted %v", s.deletes, tt.wantDeleted)
			}
			for _, id := range s.deletes {
				if id != "stale" {
					t.Errorf("deleted %q, want only the stale draft", id)
				}
			}
			if tt.wantErr {
				if _, ok := draftConflictOf(err); !ok {
					t.Errorf("err = %v, want the 2500 conflict", err)
				}
				if tt.conflicts < 0 && len(s.creates) != maxDraftAttempts {
					t.Errorf("tried %d times, want %d", len(s.creates), maxDraftAttempts)
				}
				return
			}
			if err != nil || res.File.ID != "new-link" {
				t.Errorf("postFileDraft = %+v, %v; want the new draft", res, err)
			}
		})
	}
}

func TestPostRevisionDraftClearsOwnDraft(t *testing.T) {
	for _, tt := range []struct {
		owner       string
		wantDeleted bool
	}{
		{owner: "uid", wantDeleted: true},
		{owner: "", wantDeleted: false},
		{owner: "someone-else", wantDeleted: false},
	} {
		s := &draftServer{t: t, conflicts: 1, conflict: map[string]any{
			"ConflictLinkID": "file", "ConflictRevisionID": "rev", "ConflictDraftRevisionID": "draft-rev", "ConflictDraftClientUID": tt.owner,
		}}
		server := httptest.NewServer(s)

		c := &Client{apiURL: server.URL, volumeID: "vol", tokenSource: func() (string, string) { return "uid", "access" }}
		res, err := c.postRevisionDraft(context.Background(), "a.txt", "file", createRevisionReq{CurrentRevisionID: "rev", ClientUID: c.clientUID()})
		server.Close()

		if tt.wantDeleted {
			if err != nil || res.Revision.ID != "new-rev" || len(s.deletes) != 1 {
				t.Errorf("owner %q: got %+v, %v, deletes %v; want the draft revision deleted and a new one", tt.owner, res, err, s.deletes)
			}
			continue
		}
		if err == nil || len(s.deletes) != 0 {
			t.Errorf("owner %q: err %v, deletes %v; want the conflict and nothing deleted", tt.owner, err, s.deletes)
		}
	}
}
