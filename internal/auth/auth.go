package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ProtonMail/gluon/async"
	"github.com/ProtonMail/gopenpgp/v2/crypto"
	proton "github.com/henrybear327/go-proton-api"
	"github.com/zalando/go-keyring"
)

// APIURL is Proton Drive's API base, exported so drive.putJSON can build direct requests
// against the same host go-proton-api uses (it exposes no generic authenticated-request helper).
const APIURL = "https://drive.proton.me/api"

// AppVersion is the app-version string every request must carry. Proton's SDK rules give
// third-party apps the form external-drive-{name}@{semver}-{channel}; borrowing a first-party
// or another client's name (this used rclone's "macos-drive@1.0.0-alpha.1+rclone" until Proton
// blocked it on 2026-12-08 with 422/Code 5003, "This version of the app is no longer supported")
// is against those rules and gets the app cut off without warning.
// ponytail: the version part is fixed, not the build's own version; bump it with releases.
const AppVersion = "external-drive-protondrivefs@0.30.1-stable"

// keyringService is the OS keyring service name the key password is stored under, keyed by username.
const keyringService = "proton-drive-fs"

// keyringGet is Load's keyring read, swapped in tests to count reads.
var keyringGet = keyring.Get

// Session holds the credentials needed to restore a Proton Drive client without logging in again.
type Session struct {
	Username     string
	UID          string
	AccessToken  string
	RefreshToken string
	// KeyPass is the unlocked key password kept in memory only; it is never written to disk directly.
	KeyPass []byte `json:"-"`
	// ponytail: keyring via Secret Service only; file fallback keeps headless boxes working
	// KeyPassFile holds the key password on disk, populated only when the OS keyring is unavailable.
	KeyPassFile []byte `json:"KeyPass,omitempty"`

	// mu guards UID/AccessToken against concurrent reads from Tokens and the writes the
	// AuthHandler in Client makes when go-proton-api refreshes them. A pointer field so Save's
	// onDisk := *s copy never copies a live lock; unexported, so it never round-trips through JSON.
	mu *sync.Mutex
}

func sessionDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "proton-drive-fs"), nil
}

func sessionPath() (string, error) {
	dir, err := sessionDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "session.json"), nil
}

func newManager(opts ...proton.Option) *proton.Manager {
	return proton.New(append([]proton.Option{
		proton.WithHostURL(APIURL),
		proton.WithAppVersion(AppVersion),
	}, opts...)...)
}

// Login authenticates against Proton and returns a Session ready to be saved.
// totp is called only if the account requires a second factor. When Proton demands
// human verification the error is a *HumanVerificationRequired.
func Login(ctx context.Context, username string, password []byte, totp func() (string, error)) (*Session, error) {
	return login(ctx, newManager(), username, password, totp)
}

// LoginWithHV logs in carrying the human verification token obtained after a
// *HumanVerificationRequired error. method is the verification method the token
// came from ("captcha", "email" or "sms").
func LoginWithHV(ctx context.Context, username string, password []byte, method, hvToken string, totp func() (string, error)) (*Session, error) {
	m := newManager(proton.WithTransport(hvTransport{
		base:   http.DefaultTransport,
		method: method,
		token:  hvToken,
	}))

	return login(ctx, m, username, password, totp)
}

func login(ctx context.Context, m *proton.Manager, username string, password []byte, totp func() (string, error)) (*Session, error) {
	c, a, err := m.NewClientWithLogin(ctx, username, password)
	if err != nil {
		if hv := asHumanVerification(err); hv != nil {
			return nil, hv
		}
		return nil, err
	}
	defer c.Close()

	if a.PasswordMode == proton.TwoPasswordMode {
		return nil, errors.New("two-password mode not supported")
	}

	if a.TwoFA.Enabled&proton.HasTOTP != 0 {
		if totp == nil {
			return nil, errors.New("account requires a TOTP code")
		}

		code, err := totp()
		if err != nil {
			return nil, err
		}

		if err := c.Auth2FA(ctx, proton.Auth2FAReq{TwoFactorCode: code}); err != nil {
			return nil, err
		}
	}

	user, err := c.GetUser(ctx)
	if err != nil {
		return nil, err
	}

	salts, err := c.GetSalts(ctx)
	if err != nil {
		return nil, err
	}

	keyPass, err := salts.SaltForKey(password, user.Keys.Primary().ID)
	if err != nil {
		return nil, err
	}

	return &Session{
		Username:     username,
		UID:          a.UID,
		AccessToken:  a.AccessToken,
		RefreshToken: a.RefreshToken,
		KeyPass:      keyPass,
		mu:           &sync.Mutex{},
	}, nil
}

// SessionPath returns the on-disk path the session file is read from and written to.
func SessionPath() (string, error) {
	return sessionPath()
}

// Save persists the session to disk (0600, in a 0700 directory). The key password goes to
// the OS keyring when one is available; otherwise it falls back to the session file itself.
// usedKeyring reports which of the two happened.
func (s *Session) Save() (usedKeyring bool, err error) {
	dir, err := sessionDir()
	if err != nil {
		return false, err
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}

	path, err := sessionPath()
	if err != nil {
		return false, err
	}

	onDisk := *s
	onDisk.KeyPassFile = nil
	usedKeyring = keyring.Set(keyringService, s.Username, base64.StdEncoding.EncodeToString(s.KeyPass)) == nil
	if !usedKeyring {
		onDisk.KeyPassFile = s.KeyPass
	}

	data, err := json.MarshalIndent(&onDisk, "", "  ")
	if err != nil {
		return false, err
	}

	if err := os.WriteFile(path, data, 0o600); err != nil {
		return false, err
	}

	return usedKeyring, nil
}

// Load reads a previously saved session from disk, restoring the key password from the OS
// keyring or, failing that, from the session file's fallback field.
func Load() (*Session, error) {
	path, err := sessionPath()
	if err != nil {
		return nil, err
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	s.mu = &sync.Mutex{}

	s.KeyPass = s.KeyPassFile
	if len(s.KeyPass) > 0 {
		return &s, nil
	}

	encoded, err := keyringGet(keyringService, s.Username)
	if err != nil {
		return nil, errors.New("no key password in the session file or OS keyring; run \"proton-drive-fs login\" again")
	}

	s.KeyPass, err = base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, err
	}

	return &s, nil
}

// LoggedInCheck returns the tray's periodic logged-in check: whether Load succeeds, re-running Load
// only on the first call and whenever the session file's mtime or size changed since the last one,
// and answering from that result otherwise. A missing file is logged out at once. Load reaches the
// OS keyring, and go-keyring calls Unlock on every Get, so polling Load itself would pop an unlock
// prompt every few seconds while the keyring is locked, block the poller until it is answered, and
// leave a D-Bus signal channel behind per prompt. The returned func is not safe for concurrent use;
// the tray's single poll goroutine is its only caller.
// ponytail: a keyring entry removed while the session file stays unchanged isn't noticed until the
// file changes (a login, a logout, a token refresh) or the daemon restarts.
func LoggedInCheck() func() bool {
	var (
		checked  bool
		modTime  time.Time
		size     int64
		loggedIn bool
	)

	return func() bool {
		path, err := sessionPath()
		if err != nil {
			return false
		}

		info, err := os.Stat(path)
		if err != nil {
			checked = false
			return false
		}
		if checked && info.ModTime().Equal(modTime) && info.Size() == size {
			return loggedIn
		}

		_, err = Load()
		checked, modTime, size, loggedIn = true, info.ModTime(), info.Size(), err == nil
		return loggedIn
	}
}

// Tokens returns the current UID and access token, safe to call concurrently with the
// AuthHandler that Client installs to store tokens go-proton-api refreshes.
func (s *Session) Tokens() (uid, access string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.UID, s.AccessToken
}

// Keys holds the unlocked address keyrings a session's Client call produces: the merged
// keyring (used for decrypt/verify against any of the user's addresses, as before) plus the
// per-address keyrings and address list the drive layer needs to sign writes as one specific
// address.
type Keys struct {
	Merged      *crypto.KeyRing
	ByAddressID map[string]*crypto.KeyRing
	Addresses   []proton.Address

	// TokenSource returns the current uid/access token. drive.Client uses it for requests
	// go-proton-api has no exported way to build (see internal/drive/http.go).
	TokenSource func() (uid, access string)
}

// Client restores an authenticated Proton client from the session and unlocks the address
// keyrings. Refreshed tokens are persisted automatically.
func (s *Session) Client() (*proton.Client, *Keys, error) {
	m := newManager()
	c := m.NewClient(s.UID, s.AccessToken, s.RefreshToken)

	c.AddAuthHandler(func(a proton.Auth) {
		s.mu.Lock()
		s.AccessToken = a.AccessToken
		s.RefreshToken = a.RefreshToken
		s.mu.Unlock()
		_, _ = s.Save() // ponytail: best-effort persist of refreshed tokens
		slog.Info("token refreshed", "username", s.Username)
	})

	ctx := context.Background()

	user, err := c.GetUser(ctx)
	if err != nil {
		c.Close()
		return nil, nil, err
	}

	addrs, err := c.GetAddresses(ctx)
	if err != nil {
		c.Close()
		return nil, nil, err
	}

	_, addrKRs, err := proton.Unlock(user, addrs, s.KeyPass, async.NoopPanicHandler{})
	if err != nil {
		c.Close()
		return nil, nil, err
	}

	merged, err := crypto.NewKeyRing(nil)
	if err != nil {
		c.Close()
		return nil, nil, err
	}

	for _, kr := range addrKRs {
		for _, key := range kr.GetKeys() {
			if err := merged.AddKey(key); err != nil {
				c.Close()
				return nil, nil, err
			}
		}
	}

	return c, &Keys{Merged: merged, ByAddressID: addrKRs, Addresses: addrs, TokenSource: s.Tokens}, nil
}

// Logout revokes the session on Proton's side and removes the local session file.
func (s *Session) Logout(ctx context.Context) error {
	m := newManager()
	c := m.NewClient(s.UID, s.AccessToken, s.RefreshToken)
	defer c.Close()

	authErr := c.AuthDelete(ctx)

	_ = keyring.Delete(keyringService, s.Username) // ponytail: best-effort, not-found included

	path, err := sessionPath()
	if err != nil {
		return err
	}

	if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && authErr == nil {
		return rmErr
	}

	return authErr
}
