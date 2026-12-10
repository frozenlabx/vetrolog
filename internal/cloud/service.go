// Package cloud is the app's side of VetroLog Cloud: the signed-in session,
// this device's keys, end-to-end encryption setup, the recovery key and
// device approvals. All decryption happens here; the server only ever sees
// public keys, wrapped keys and ciphertext.
package cloud

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"vetrolog/cloud/protocol"
	"vetrolog/internal/cloud/api"
	"vetrolog/internal/cloud/crypto"
)

// Secrets keeps this device's private material (see secretstore.FileStore).
type Secrets interface {
	GetOrCreate(name string, size int) ([]byte, error)
	Get(name string) ([]byte, error)
	Put(name string, data []byte) error
	Delete(name string) error
	DeleteKey(name string) error // a GetOrCreate key
}

// KV is a small local key/value table (localstore.DB). It pins other
// devices' keys.
type KV interface {
	GetKV(ctx context.Context, key string) (string, bool, error)
	SetKV(ctx context.Context, key, value string) error
}

// Options configure New.
type Options struct {
	APIURL     string // empty: cloud features are off
	AppVersion string
	Surface    string // protocol.SurfaceDesktop or protocol.SurfaceVSCode
	Secrets    Secrets
	KV         KV // nil: pins are kept in memory only
	// SignInURL starts a Google sign-in whose ID token carries nonce, and
	// returns the URL to open. The token comes back via CompleteSignIn.
	SignInURL func(nonce string) (string, error)
}

// Errors shown to the user as they are.
var (
	ErrNotConfigured = errors.New("VetroLog Cloud is not available in this build.")
	ErrNotSignedIn   = errors.New("Sign in to VetroLog Cloud first.")
	ErrNotApproved   = errors.New("This device is waiting for approval. Approve it from a device that is already signed in, or use your recovery key.")
	ErrLocked        = errors.New("This device doesn't have the encryption keys yet.")
	ErrNotSetUp      = errors.New("Encryption isn't set up for this account yet.")
	ErrAlreadySetUp  = errors.New("Encryption is already set up for this account. Approve this device from another device, or use your recovery key.")
	ErrWrongRecovery = errors.New("That recovery key is not the one for this account.")
)

// Secret names.
const (
	secretDevice  = "cloud-device"  // 64 random bytes: HPKE seed | Ed25519 seed
	secretSession = "cloud-session" // storedSession JSON
)

func accountSecret(userID string) string { return "cloud-account-" + strings.ToLower(userID) }

const signInTTL = 10 * time.Minute

// storedSession is what survives a restart. The access token stays in memory.
type storedSession struct {
	RefreshToken          string          `json:"refresh_token"`
	RefreshTokenExpiresAt time.Time       `json:"refresh_token_expires_at"`
	User                  protocol.User   `json:"user"`
	Device                protocol.Device `json:"device"`
}

// DeviceInfo is a device as the UI shows it. Fingerprint is computed here
// from the device's public keys, never taken from the server.
type DeviceInfo struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Platform    string    `json:"platform"`
	Surface     string    `json:"surface"`
	Status      string    `json:"status"`
	Fingerprint string    `json:"fingerprint"`
	CreatedAt   time.Time `json:"createdAt"`
	LastSeenAt  time.Time `json:"lastSeenAt"`
	Current     bool      `json:"current"`
	// KeyChanged means the server now reports different keys for a device
	// this one already knew: its grants are ignored. Revoke it.
	KeyChanged bool `json:"keyChanged"`
}

// UserInfo is the signed-in account.
type UserInfo struct {
	ID      string `json:"id"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	Picture string `json:"picture"`
}

// Status is everything the UI needs to draw the cloud section.
type Status struct {
	Available         bool        `json:"available"`
	SignedIn          bool        `json:"signedIn"`
	SigningIn         bool        `json:"signingIn"`
	User              *UserInfo   `json:"user,omitempty"`
	Device            *DeviceInfo `json:"device,omitempty"`
	SetupDone         bool        `json:"setupDone"`
	RecoveryConfirmed bool        `json:"recoveryConfirmed"`
	Unlocked          bool        `json:"unlocked"`
	// RotationPending: a revoked device may still hold the vault keys;
	// they are rotated once sync is available.
	RotationPending bool       `json:"rotationPending"`
	Offline         bool       `json:"offline"`
	Error           string     `json:"error,omitempty"`
	Sync            SyncStatus `json:"sync"`
	// CodeSignIn: a sign-in with a code is waiting for the user to enter it.
	CodeSignIn *CodeSignIn `json:"codeSignIn,omitempty"`
}

// Service is one process's view of VetroLog Cloud. Safe for concurrent use.
type Service struct {
	opts Options
	api  *api.Client // nil when not configured

	op sync.Mutex // serializes network operations

	mu         sync.Mutex
	session    *storedSession
	access     string
	accessExp  time.Time
	device     *crypto.DeviceKeys
	keys       *protocol.Keys
	vaultKeys  map[string]map[uint32]crypto.VaultKey
	pending    map[string]pendingSignIn // by nonce
	offline    bool
	lastError  string
	memPins    map[string]string
	now        func() time.Time
	rotatePend bool

	sync       *SyncOptions
	nudgeCh    chan struct{}
	leaseOwner string
	syncStatus SyncStatus
	code       *codeSignIn // sign-in with a code in progress
	// workspacePushedAt: open tabs upload at most every workspaceInterval
	// on the automatic schedule (they change with every keystroke).
	workspacePushedAt time.Time
}

type pendingSignIn struct {
	nonceID string
	expires time.Time
}

// New returns the service. With no APIURL every method but Status returns
// ErrNotConfigured.
func New(opts Options) (*Service, error) {
	s := &Service{opts: opts, vaultKeys: map[string]map[uint32]crypto.VaultKey{},
		pending: map[string]pendingSignIn{}, memPins: map[string]string{}, now: time.Now}
	if opts.APIURL == "" {
		return s, nil
	}
	if opts.Secrets == nil {
		return nil, errors.New("cloud: no secret store")
	}
	c, err := api.New(opts.APIURL, opts.AppVersion)
	if err != nil {
		return nil, err
	}
	s.api = c
	if opts.KV != nil {
		if v, ok, _ := opts.KV.GetKV(context.Background(), kvRotationPending); ok && v == "1" {
			s.rotatePend = true
		}
	}
	return s, nil
}

// Available reports whether cloud features are configured in this build.
func (s *Service) Available() bool { return s != nil && s.api != nil }

// ---- local state ----------------------------------------------------------

// loadSessionLocked reads the stored session (another process may have
// rotated the refresh token). Caller holds s.mu.
func (s *Service) loadSessionLocked() *storedSession {
	raw, err := s.opts.Secrets.Get(secretSession)
	if err != nil || len(raw) == 0 {
		s.session = nil
		return nil
	}
	var st storedSession
	if json.Unmarshal(raw, &st) != nil || st.RefreshToken == "" {
		s.session = nil
		return nil
	}
	if s.session == nil || s.session.RefreshToken != st.RefreshToken {
		s.access = "" // the token belongs to an older refresh token
	}
	s.session = &st
	return s.session
}

func (s *Service) saveSessionLocked(sess *protocol.Session) error {
	st := storedSession{RefreshToken: sess.RefreshToken, RefreshTokenExpiresAt: sess.RefreshTokenExpiresAt, User: sess.User, Device: sess.Device}
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := s.opts.Secrets.Put(secretSession, raw); err != nil {
		return err
	}
	s.session = &st
	s.access, s.accessExp = sess.AccessToken, sess.AccessTokenExpiresAt
	return nil
}

// clearLocked forgets the session and every key in memory. With
// forgetDevice, this device's keys are deleted too (signed out for good).
func (s *Service) clearLocked(forgetDevice bool) {
	_ = s.opts.Secrets.Delete(secretSession)
	if forgetDevice {
		_ = s.opts.Secrets.DeleteKey(secretDevice)
		s.device = nil
	}
	s.session, s.access, s.keys = nil, "", nil
	s.vaultKeys = map[string]map[uint32]crypto.VaultKey{}
	s.rotatePend = false
}

func (s *Service) deviceKeysLocked() (*crypto.DeviceKeys, error) {
	if s.device != nil {
		return s.device, nil
	}
	seed, err := s.opts.Secrets.GetOrCreate(secretDevice, 64)
	if err != nil {
		return nil, fmt.Errorf("could not create this device's keys: %w", err)
	}
	dk, err := crypto.UnmarshalDeviceKeys(append([]byte{'V', 'D', 1}, seed...))
	if err != nil {
		return nil, err
	}
	s.device = dk
	return dk, nil
}

// pin remembers (on first sight) or checks a device's fingerprint.
func (s *Service) pin(ctx context.Context, deviceID, fingerprint string, trustNew bool) (changed bool) {
	key := "cloud.pin." + deviceID
	var have string
	var ok bool
	if s.opts.KV != nil {
		var err error
		if have, ok, err = s.opts.KV.GetKV(ctx, key); err != nil {
			return false
		}
	} else {
		have, ok = s.memPins[key]
	}
	if ok {
		return have != fingerprint
	}
	if trustNew {
		if s.opts.KV != nil {
			_ = s.opts.KV.SetKV(ctx, key, fingerprint)
		} else {
			s.memPins[key] = fingerprint
		}
	}
	return false
}

// ---- status ---------------------------------------------------------------

// Status is the last known state. It never touches the network.
func (s *Service) Status() Status {
	if !s.Available() {
		return Status{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Available: true, Offline: s.offline, Error: s.lastError, RotationPending: s.rotatePend, Sync: s.syncStatus}
	now := s.now()
	for n, p := range s.pending {
		if now.After(p.expires) {
			delete(s.pending, n)
		}
	}
	st.SigningIn = len(s.pending) > 0 || s.code != nil
	if s.code != nil {
		cs := s.code.info
		st.CodeSignIn = &cs
	}
	sess := s.loadSessionLocked()
	if sess == nil {
		return st
	}
	st.SignedIn = true
	st.User = &UserInfo{ID: sess.User.ID, Email: sess.User.Email, Name: sess.User.Name, Picture: sess.User.Picture}
	cur := s.currentDeviceLocked(sess)
	st.Device = &cur
	if s.keys != nil {
		st.SetupDone = s.keys.SetupDone
		st.RecoveryConfirmed = s.keys.RecoveryConfirmed
		st.Unlocked = s.unlockedLocked()
	}
	return st
}

func (s *Service) currentDeviceLocked(sess *storedSession) DeviceInfo {
	d := sess.Device
	if s.keys != nil {
		for _, k := range s.keys.Devices {
			if k.ID == d.ID {
				d = k.Device
			}
		}
	}
	info := DeviceInfo{ID: d.ID, Name: d.Name, Platform: d.Platform, Surface: d.Surface, Status: d.Status,
		CreatedAt: d.CreatedAt, LastSeenAt: d.LastSeenAt, Current: true}
	if dk, err := s.deviceKeysLocked(); err == nil {
		info.Fingerprint = dk.Fingerprint()
	}
	return info
}

func (s *Service) unlockedLocked() bool {
	if s.keys == nil || len(s.keys.Vaults) == 0 {
		return false
	}
	for _, v := range s.keys.Vaults {
		if _, ok := s.vaultKeys[v.ID][uint32(v.CurrentKeyVersion)]; !ok {
			return false
		}
	}
	return true
}

// Refresh fetches the account's keys and devices, and unlocks this
// device's vault keys. Offline, it keeps the last known state.
func (s *Service) Refresh(ctx context.Context) (Status, error) {
	if !s.Available() {
		return Status{}, ErrNotConfigured
	}
	s.op.Lock()
	err := s.refreshKeys(ctx)
	s.op.Unlock()
	st := s.Status()
	if err == nil && st.Unlocked && st.RecoveryConfirmed && !st.Sync.Ready {
		s.Nudge() // just approved: start syncing
	}
	return st, err
}

// refreshKeys loads Keys and unwraps the grants. Caller holds s.op.
func (s *Service) refreshKeys(ctx context.Context) error {
	var k *protocol.Keys
	err := s.call(ctx, func(access string) (err error) {
		k, err = s.api.Keys(ctx, access)
		return err
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offline = errors.Is(err, api.ErrOffline)
	if err != nil {
		return err
	}
	s.keys = k
	s.unwrapLocked(ctx)
	return nil
}

// unwrapLocked unwraps every grant to this device whose signature checks
// out against a known, unchanged device key.
func (s *Service) unwrapLocked(ctx context.Context) {
	if s.session == nil || s.keys == nil {
		return
	}
	dk, err := s.deviceKeysLocked()
	if err != nil {
		return
	}
	me := s.session.Device.ID
	signers := map[string]protocol.DevicePublic{}
	for _, d := range s.keys.Devices {
		fp := crypto.Fingerprint(d.EncPublicKey, d.SignPublicKey)
		trusted := d.Status != protocol.DevicePending
		if d.ID == me {
			// Our own entry must carry our own keys.
			if !bytes.Equal(d.SignPublicKey, dk.SignPublic()) || !bytes.Equal(d.EncPublicKey, dk.EncPublic()) {
				continue
			}
		} else if s.pin(ctx, d.ID, fp, trusted) || !trusted {
			continue
		}
		signers[d.ID] = d
	}
	for _, g := range s.keys.Grants {
		if g.GranteeType != protocol.GranteeDevice || g.GranteeID != me {
			continue
		}
		signer, ok := signers[g.GrantedBy]
		if !ok || !protocol.VerifyGrant(signer.SignPublicKey, g) {
			log.Printf("[Cloud] ignoring a vault key grant that does not verify (vault %s v%d)", g.VaultID, g.KeyVersion)
			continue
		}
		cg := crypto.Grant{VaultID: g.VaultID, KeyVersion: uint32(g.KeyVersion), GranteeType: crypto.GranteeDevice, GranteeID: me}
		vk, err := crypto.UnwrapVaultKey(dk.Enc, g.WrappedKey, cg)
		if err != nil {
			log.Printf("[Cloud] could not unwrap vault key (vault %s v%d)", g.VaultID, g.KeyVersion)
			continue
		}
		if s.vaultKeys[g.VaultID] == nil {
			s.vaultKeys[g.VaultID] = map[uint32]crypto.VaultKey{}
		}
		s.vaultKeys[g.VaultID][vk.Version] = vk
	}
	// Older key versions are sealed under the next one: walk down the chain.
	for progress := true; progress; {
		progress = false
		for _, e := range s.keys.KeyChain {
			keys := s.vaultKeys[e.VaultID]
			if keys == nil {
				continue
			}
			v := uint32(e.KeyVersion)
			next, ok := keys[v+1]
			if _, have := keys[v]; have || !ok {
				continue
			}
			raw, err := crypto.OpenItem(next, chainRef(e.VaultID, v), e.Sealed)
			if err != nil {
				log.Printf("[Cloud] could not open old vault key (vault %s v%d)", e.VaultID, v)
				continue
			}
			if old, err := crypto.VaultKeyFromBytes(v, raw); err == nil {
				keys[v] = old
				progress = true
			}
		}
	}
}

// chainRef is where an old vault key version is sealed under the next one.
func chainRef(vaultID string, oldVersion uint32) crypto.ItemRef {
	return crypto.ItemRef{VaultID: vaultID, ItemID: fmt.Sprintf("keychain/%d", oldVersion), ItemType: protocol.TypeVaultKey}
}

// VaultKey returns a vault's key of the given version, if this device has it.
func (s *Service) VaultKey(vaultID string, version uint32) (crypto.VaultKey, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vk, ok := s.vaultKeys[vaultID][version]
	return vk, ok
}

// ---- tokens ---------------------------------------------------------------

// sessionGone reports an error after which the session can't be used.
func sessionGone(err error) bool {
	var e *api.Error
	if !errors.As(err, &e) {
		return false
	}
	return e.Code == protocol.CodeDeviceRevoked || (e.Status == 401 && e.Code != protocol.CodeTokenExpired)
}

// call runs fn with a valid access token, refreshing once if it expired.
// Caller holds s.op.
func (s *Service) call(ctx context.Context, fn func(access string) error) error {
	tok, err := s.accessToken(ctx, false)
	if err != nil {
		return err
	}
	err = fn(tok)
	if api.IsCode(err, protocol.CodeTokenExpired) {
		if tok, err = s.accessToken(ctx, true); err != nil {
			return err
		}
		err = fn(tok)
	}
	if sessionGone(err) {
		s.mu.Lock()
		s.clearLocked(true)
		s.lastError = "You were signed out of VetroLog Cloud on this device."
		s.mu.Unlock()
	}
	return err
}

// accessToken returns a fresh access token, spending the refresh token
// (signed with the device key) when needed. Caller holds s.op.
func (s *Service) accessToken(ctx context.Context, force bool) (string, error) {
	s.mu.Lock()
	sess := s.loadSessionLocked()
	if sess == nil {
		s.mu.Unlock()
		return "", ErrNotSignedIn
	}
	if !force && s.access != "" && s.now().Add(30*time.Second).Before(s.accessExp) {
		tok := s.access
		s.mu.Unlock()
		return tok, nil
	}
	dk, err := s.deviceKeysLocked()
	s.mu.Unlock()
	if err != nil {
		return "", err
	}

	refresh := sess.RefreshToken
	for attempt := 0; ; attempt++ {
		ns, err := s.api.Refresh(ctx, refresh, dk.Sign)
		if err == nil {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.offline = false
			if err := s.saveSessionLocked(ns); err != nil {
				return "", err
			}
			return ns.AccessToken, nil
		}
		if api.IsCode(err, protocol.CodeRefreshInProgress) && attempt < 4 {
			// Another VetroLog process on this machine just refreshed: wait
			// for it to store the new token, then use that.
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(time.Duration(300*(attempt+1)) * time.Millisecond):
			}
			s.mu.Lock()
			if st := s.loadSessionLocked(); st != nil {
				refresh = st.RefreshToken
			}
			s.mu.Unlock()
			continue
		}
		s.mu.Lock()
		s.offline = errors.Is(err, api.ErrOffline)
		if sessionGone(err) {
			s.clearLocked(true)
			s.lastError = "Your VetroLog Cloud session ended. Please sign in again."
		}
		s.mu.Unlock()
		return "", err
	}
}

// ---- sign-in --------------------------------------------------------------

// BeginSignIn starts signing in: it returns the Google URL to open. The
// sign-in finishes in the background (CompleteSignIn); poll Status.
func (s *Service) BeginSignIn(ctx context.Context) (string, error) {
	if !s.Available() {
		return "", ErrNotConfigured
	}
	if s.opts.SignInURL == nil {
		return "", errors.New("Google sign-in is not configured in this build.")
	}
	n, err := s.api.Nonce(ctx)
	if err != nil {
		return "", err
	}
	u, err := s.opts.SignInURL(n.Nonce)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	s.pending[n.Nonce] = pendingSignIn{nonceID: n.NonceID, expires: s.now().Add(signInTTL)}
	s.lastError = ""
	s.mu.Unlock()
	return u, nil
}

// CancelSignIn forgets sign-ins in progress (the user closed the dialog).
func (s *Service) CancelSignIn() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = map[string]pendingSignIn{}
	if s.code != nil {
		s.code.cancel()
		s.code = nil
	}
}

// CompleteSignIn exchanges Google's ID token for a VetroLog Cloud session.
// It is called by the Google sign-in callback.
func (s *Service) CompleteSignIn(ctx context.Context, idToken, nonce string) error {
	if !s.Available() {
		return ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	s.mu.Lock()
	p, ok := s.pending[nonce]
	delete(s.pending, nonce)
	dk, err := s.deviceKeysLocked()
	s.mu.Unlock()
	if !ok {
		return errors.New("this sign-in was not started here or has expired")
	}
	if err != nil {
		return s.fail(err)
	}
	sess, err := s.api.SignInWithGoogle(ctx, protocol.GoogleSignInRequest{
		IDToken: idToken, NonceID: p.nonceID, Device: s.registration(dk),
	})
	if err != nil {
		return s.fail(err)
	}
	return s.signedIn(ctx, sess)
}

func (s *Service) registration(dk *crypto.DeviceKeys) protocol.DeviceRegistration {
	return protocol.DeviceRegistration{
		Name: deviceName(), Platform: runtime.GOOS, Surface: s.opts.Surface,
		EncPublicKey: dk.EncPublic(), SignPublicKey: dk.SignPublic(),
	}
}

// signedIn stores a new session. Caller holds s.op.
func (s *Service) signedIn(ctx context.Context, sess *protocol.Session) error {
	s.mu.Lock()
	s.clearLocked(false)
	err := s.saveSessionLocked(sess)
	s.lastError = ""
	s.mu.Unlock()
	if err != nil {
		return s.fail(err)
	}
	if err := s.refreshKeys(ctx); err != nil {
		log.Printf("[Cloud] signed in; loading keys failed: %v", err)
	}
	s.Nudge()
	return nil
}

func (s *Service) fail(err error) error {
	s.mu.Lock()
	s.lastError = err.Error()
	s.mu.Unlock()
	return err
}

func deviceName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "My computer"
	}
	h = strings.TrimSuffix(strings.TrimSuffix(h, ".local"), ".lan")
	if len(h) > 60 {
		h = h[:60]
	}
	return h
}

// SignOut removes this device from the account (the server revokes it) and
// forgets its keys. If the server can't be reached, the device is still
// signed out here; revoke it from another device later.
func (s *Service) SignOut(ctx context.Context) error {
	if !s.Available() {
		return ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	err := s.call(ctx, func(access string) error { return s.api.Logout(ctx, access) })
	s.mu.Lock()
	s.clearLocked(true)
	s.lastError = ""
	s.mu.Unlock()
	if err != nil && !errors.Is(err, ErrNotSignedIn) && !sessionGone(err) {
		log.Printf("[Cloud] sign-out could not reach the server: %v", err)
	}
	return nil
}

// DeleteAccount deletes the VetroLog Cloud account and everything stored in
// it, after the user typed the account's email address (confirm). Data on
// this device stays; other devices are signed out. Only an approved device
// can do it.
func (s *Service) DeleteAccount(ctx context.Context, confirm string) error {
	if !s.Available() {
		return ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	if err := s.call(ctx, func(access string) error { return s.api.DeleteAccount(ctx, access, confirm) }); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session != nil {
		_ = s.opts.Secrets.Delete(accountSecret(s.session.User.ID))
		_ = s.opts.Secrets.DeleteKey(accountSecret(s.session.User.ID))
	}
	s.clearLocked(true)
	s.lastError = ""
	return nil
}

// ExportAccount returns, as indented JSON, everything VetroLog Cloud stores
// about the account (item contents stay encrypted).
func (s *Service) ExportAccount(ctx context.Context) ([]byte, error) {
	if !s.Available() {
		return nil, ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	var out *protocol.AccountExport
	if err := s.call(ctx, func(access string) (err error) {
		out, err = s.api.ExportAccount(ctx, access)
		return err
	}); err != nil {
		return nil, err
	}
	return json.MarshalIndent(out, "", "  ")
}

// ---- encryption setup and recovery ---------------------------------------

// activeLocked checks this device may use keys. Caller holds s.mu.
func (s *Service) activeLocked() error {
	if s.session == nil {
		return ErrNotSignedIn
	}
	if cur := s.currentDeviceLocked(s.session); cur.Status != protocol.DeviceActive {
		return ErrNotApproved
	}
	return nil
}

// SetupEncryption sets up end-to-end encryption for the account (on its
// first device) and returns the recovery key, to be shown to the user once.
func (s *Service) SetupEncryption(ctx context.Context) (string, error) {
	if !s.Available() {
		return "", ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	if err := s.refreshKeys(ctx); err != nil {
		return "", err
	}
	s.mu.Lock()
	if err := s.activeLocked(); err != nil {
		s.mu.Unlock()
		return "", err
	}
	if s.keys.SetupDone {
		s.mu.Unlock()
		return "", ErrAlreadySetUp
	}
	dk, err := s.deviceKeysLocked()
	user, me := s.session.User.ID, s.session.Device.ID
	s.mu.Unlock()
	if err != nil {
		return "", err
	}

	vaultID := uuid.Must(uuid.NewV7()).String()
	vk, err := crypto.NewVaultKey(1)
	if err != nil {
		return "", err
	}
	// Account keys: for sharing with teams later. Kept on this device for
	// now; synced inside the vault once sync exists.
	account, err := crypto.NewDeviceKeys()
	if err != nil {
		return "", err
	}
	accountRaw, err := account.Marshal()
	if err != nil {
		return "", err
	}
	rk, err := crypto.NewRecoveryKey()
	if err != nil {
		return "", err
	}
	rkEnc, err := rk.EncKey()
	if err != nil {
		return "", err
	}
	rkPub := rkEnc.PublicKey().Bytes()

	devGrant, err := s.wrap(dk, dk.EncPublic(), vk, vaultID, protocol.GranteeDevice, me)
	if err != nil {
		return "", err
	}
	recGrant, err := s.wrap(dk, rkPub, vk, vaultID, protocol.GranteeRecovery, user)
	if err != nil {
		return "", err
	}
	req := protocol.CryptoSetupRequest{
		AccountEncPublicKey: account.EncPublic(), AccountSignPublicKey: account.SignPublic(),
		RecoveryKEMPublicKey: rkPub, RecoveryAuthPublicKey: rk.AuthKey().Public().(ed25519.PublicKey),
		VaultID: vaultID, Grants: []protocol.WrappedGrant{devGrant, recGrant},
	}
	err = s.call(ctx, func(access string) error { return s.api.Setup(ctx, access, req) })
	if api.IsCode(err, protocol.CodeAlreadySetUp) {
		return "", ErrAlreadySetUp
	}
	if err != nil {
		return "", err
	}
	if err := s.opts.Secrets.Put(accountSecret(user), accountRaw); err != nil {
		log.Printf("[Cloud] could not store the account keys: %v", err)
	}
	if err := s.refreshKeys(ctx); err != nil {
		// Setup is done; the key is still usable from memory.
		s.mu.Lock()
		if s.vaultKeys[vaultID] == nil {
			s.vaultKeys[vaultID] = map[uint32]crypto.VaultKey{}
		}
		s.vaultKeys[vaultID][1] = vk
		s.mu.Unlock()
	}
	return rk.String(), nil
}

// wrap wraps vk for recipient and signs the grant with this device's key.
func (s *Service) wrap(dk *crypto.DeviceKeys, recipient []byte, vk crypto.VaultKey, vaultID, granteeType, granteeID string) (protocol.WrappedGrant, error) {
	cg := crypto.Grant{VaultID: vaultID, KeyVersion: vk.Version, GranteeType: granteeType, GranteeID: granteeID}
	wrapped, err := crypto.WrapVaultKey(recipient, vk, cg)
	if err != nil {
		return protocol.WrappedGrant{}, err
	}
	return protocol.WrappedGrant{
		VaultID: vaultID, KeyVersion: int(vk.Version), GranteeType: granteeType, GranteeID: granteeID,
		WrappedKey: wrapped, Signature: crypto.SignGrant(dk.Sign, cg, wrapped),
	}, nil
}

// recoveryMatches checks typed is the account's current recovery key.
func recoveryMatches(typed string, k *protocol.Keys) (*crypto.RecoveryKey, error) {
	rk, err := crypto.ParseRecoveryKey(typed)
	if err != nil {
		return nil, err
	}
	enc, err := rk.EncKey()
	if err != nil {
		return nil, err
	}
	if k == nil || !k.SetupDone {
		return nil, ErrNotSetUp
	}
	if !bytes.Equal(enc.PublicKey().Bytes(), k.RecoveryKEMPublicKey) {
		return nil, ErrWrongRecovery
	}
	return rk, nil
}

// ConfirmRecoveryKey checks the user saved the recovery key (they type it
// back) and records that on the account.
func (s *Service) ConfirmRecoveryKey(ctx context.Context, typed string) error {
	if !s.Available() {
		return ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	if err := s.refreshKeys(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	k := s.keys
	s.mu.Unlock()
	if _, err := recoveryMatches(typed, k); err != nil {
		if errors.Is(err, ErrWrongRecovery) {
			return errors.New("That doesn't match the recovery key shown. Check each character and try again.")
		}
		return err
	}
	if err := s.call(ctx, func(access string) error { return s.api.ConfirmRecovery(ctx, access) }); err != nil {
		return err
	}
	defer s.Nudge()
	return s.refreshKeys(ctx)
}

// RecoverWithKey gets the vault keys back with the recovery key, on a
// device that is waiting for approval (or lost its keys). The device
// becomes active.
func (s *Service) RecoverWithKey(ctx context.Context, typed string) error {
	if !s.Available() {
		return ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	if err := s.refreshKeys(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	k := s.keys
	var user, me string
	if s.session != nil {
		user, me = s.session.User.ID, s.session.Device.ID
	}
	dk, err := s.deviceKeysLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	rk, err := recoveryMatches(typed, k)
	if err != nil {
		return err
	}
	rkEnc, err := rk.EncKey()
	if err != nil {
		return err
	}

	var ch *protocol.RecoveryChallenge
	if err := s.call(ctx, func(access string) (err error) {
		ch, err = s.api.RecoveryChallenge(ctx, access)
		return err
	}); err != nil {
		return err
	}
	var grants []protocol.WrappedGrant
	for _, g := range ch.Grants {
		cg := crypto.Grant{VaultID: g.VaultID, KeyVersion: uint32(g.KeyVersion), GranteeType: crypto.GranteeRecovery, GranteeID: user}
		vk, err := crypto.UnwrapVaultKey(rkEnc, g.WrappedKey, cg)
		if err != nil {
			return errors.New("The recovery key could not open your vault keys. Contact support if this keeps happening.")
		}
		ng, err := s.wrap(dk, dk.EncPublic(), vk, g.VaultID, protocol.GranteeDevice, me)
		if err != nil {
			return err
		}
		grants = append(grants, ng)
	}
	req := protocol.RecoveryCompleteRequest{
		ChallengeID: ch.ChallengeID,
		Signature:   crypto.SignRecoveryChallenge(rk.AuthKey(), ch.Challenge),
		Grants:      grants,
	}
	err = s.call(ctx, func(access string) error { return s.api.RecoveryComplete(ctx, access, req) })
	if api.IsCode(err, protocol.CodeUnauthorized) {
		return ErrWrongRecovery
	}
	if err != nil {
		return err
	}
	if err := s.refreshKeys(ctx); err != nil {
		return err
	}
	// Now active, this device can see the others: check the keys it got
	// from recovery were wrapped by one of this account's devices, not
	// planted by the server.
	s.mu.Lock()
	defer s.mu.Unlock()
	known := map[string]protocol.DevicePublic{}
	if s.keys != nil {
		for _, d := range s.keys.Devices {
			known[d.ID] = d
		}
	}
	for _, g := range ch.Grants {
		signer, ok := known[g.GrantedBy]
		if !ok || !protocol.VerifyGrant(signer.SignPublicKey, g) {
			s.vaultKeys = map[string]map[uint32]crypto.VaultKey{}
			return errors.New("The recovered keys could not be verified, so they were not used. Please contact support before using cloud sync.")
		}
	}
	go s.Nudge()
	return nil
}

// RotateRecoveryKey replaces the recovery key (after it was used, or if it
// may have leaked) and returns the new one, to be shown once and confirmed.
func (s *Service) RotateRecoveryKey(ctx context.Context) (string, error) {
	if !s.Available() {
		return "", ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	if err := s.refreshKeys(ctx); err != nil {
		return "", err
	}
	s.mu.Lock()
	if err := s.activeLocked(); err != nil {
		s.mu.Unlock()
		return "", err
	}
	if !s.keys.SetupDone {
		s.mu.Unlock()
		return "", ErrNotSetUp
	}
	if !s.unlockedLocked() {
		s.mu.Unlock()
		return "", ErrLocked
	}
	dk, err := s.deviceKeysLocked()
	user := s.session.User.ID
	current := s.currentKeysLocked()
	s.mu.Unlock()
	if err != nil {
		return "", err
	}
	rk, err := crypto.NewRecoveryKey()
	if err != nil {
		return "", err
	}
	rkEnc, err := rk.EncKey()
	if err != nil {
		return "", err
	}
	req := protocol.RecoveryRotateRequest{KEMPublicKey: rkEnc.PublicKey().Bytes(), AuthPublicKey: rk.AuthKey().Public().(ed25519.PublicKey)}
	for vaultID, vk := range current {
		g, err := s.wrap(dk, req.KEMPublicKey, vk, vaultID, protocol.GranteeRecovery, user)
		if err != nil {
			return "", err
		}
		req.Grants = append(req.Grants, g)
	}
	if err := s.call(ctx, func(access string) error { return s.api.RotateRecovery(ctx, access, req) }); err != nil {
		return "", err
	}
	_ = s.refreshKeys(ctx)
	return rk.String(), nil
}

// currentKeysLocked is each vault's current key. Caller holds s.mu and has
// checked unlockedLocked.
func (s *Service) currentKeysLocked() map[string]crypto.VaultKey {
	out := map[string]crypto.VaultKey{}
	for _, v := range s.keys.Vaults {
		out[v.ID] = s.vaultKeys[v.ID][uint32(v.CurrentKeyVersion)]
	}
	return out
}

// ---- devices --------------------------------------------------------------

// ListDevices returns the account's devices (pending first), with
// fingerprints computed on this device.
func (s *Service) ListDevices(ctx context.Context) ([]DeviceInfo, error) {
	if !s.Available() {
		return nil, ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	if err := s.refreshKeys(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session == nil || s.keys == nil {
		return nil, ErrNotSignedIn
	}
	out := []DeviceInfo{}
	for _, d := range s.keys.Devices {
		fp := crypto.Fingerprint(d.EncPublicKey, d.SignPublicKey)
		info := DeviceInfo{ID: d.ID, Name: d.Name, Platform: d.Platform, Surface: d.Surface, Status: d.Status,
			Fingerprint: fp, CreatedAt: d.CreatedAt, LastSeenAt: d.LastSeenAt, Current: d.ID == s.session.Device.ID}
		if !info.Current {
			info.KeyChanged = s.pin(ctx, d.ID, fp, d.Status == protocol.DeviceActive)
		}
		out = append(out, info)
	}
	rank := func(st string) int {
		switch st {
		case protocol.DevicePending:
			return 0
		case protocol.DeviceActive:
			return 1
		}
		return 2
	}
	for i := 1; i < len(out); i++ { // stable insertion sort: few devices
		for j := i; j > 0 && rank(out[j].Status) < rank(out[j-1].Status); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out, nil
}

// ApproveDevice lets a waiting device in: it gets the vault keys, wrapped
// to its public key. fingerprint is what the user compared on both screens;
// if the server's keys for the device don't match it, nothing is shared.
func (s *Service) ApproveDevice(ctx context.Context, deviceID, fingerprint string) error {
	if !s.Available() {
		return ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	if err := s.refreshKeys(ctx); err != nil {
		return err
	}
	s.mu.Lock()
	if err := s.activeLocked(); err != nil {
		s.mu.Unlock()
		return err
	}
	if !s.unlockedLocked() {
		s.mu.Unlock()
		return ErrLocked
	}
	var target *protocol.DevicePublic
	for i := range s.keys.Devices {
		if s.keys.Devices[i].ID == deviceID {
			target = &s.keys.Devices[i]
		}
	}
	dk, err := s.deviceKeysLocked()
	current := s.currentKeysLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if target == nil || target.Status != protocol.DevicePending {
		return errors.New("That device is no longer waiting for approval.")
	}
	fp := crypto.Fingerprint(target.EncPublicKey, target.SignPublicKey)
	if normalizeFingerprint(fp) != normalizeFingerprint(fingerprint) {
		return errors.New("The security code doesn't match. Don't approve this device: it may not be yours.")
	}
	var req protocol.ApproveDeviceRequest
	for vaultID, vk := range current {
		g, err := s.wrap(dk, target.EncPublicKey, vk, vaultID, protocol.GranteeDevice, deviceID)
		if err != nil {
			return err
		}
		req.Grants = append(req.Grants, g)
	}
	if err := s.call(ctx, func(access string) error { return s.api.ApproveDevice(ctx, access, deviceID, req) }); err != nil {
		return err
	}
	s.mu.Lock()
	s.pin(ctx, deviceID, fp, true)
	s.mu.Unlock()
	return s.refreshKeys(ctx)
}

func normalizeFingerprint(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

// DenyDevice refuses a waiting device.
func (s *Service) DenyDevice(ctx context.Context, deviceID string) error {
	if !s.Available() {
		return ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	return s.call(ctx, func(access string) error { return s.api.DenyDevice(ctx, access, deviceID) })
}

// RevokeDevice signs another device out for good. It reports whether the
// device had the vault keys (they will be rotated once sync is available;
// the user should also change the database passwords it could see).
func (s *Service) RevokeDevice(ctx context.Context, deviceID string) (bool, error) {
	if !s.Available() {
		return false, ErrNotConfigured
	}
	s.op.Lock()
	defer s.op.Unlock()
	var r *protocol.RevokeDeviceResponse
	err := s.call(ctx, func(access string) (err error) {
		r, err = s.api.RevokeDevice(ctx, access, deviceID)
		return err
	})
	if err != nil {
		return false, err
	}
	if r.RotationRequired {
		s.mu.Lock()
		s.rotatePend = true
		s.mu.Unlock()
		if s.opts.KV != nil {
			_ = s.opts.KV.SetKV(ctx, kvRotationPending, "1")
		}
	}
	_ = s.refreshKeys(ctx)
	if r.RotationRequired {
		s.Nudge()
	}
	return r.RotationRequired, nil
}

// RenameDevice renames a device of the account.
func (s *Service) RenameDevice(ctx context.Context, deviceID, name string) error {
	if !s.Available() {
		return ErrNotConfigured
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("Please enter a name.")
	}
	s.op.Lock()
	defer s.op.Unlock()
	if err := s.call(ctx, func(access string) error { return s.api.RenameDevice(ctx, access, deviceID, name) }); err != nil {
		return err
	}
	return s.refreshKeys(ctx)
}

// DefaultAPIURL is the VetroLog Cloud API that release builds use, set with
// -ldflags "-X vetrolog/internal/cloud.DefaultAPIURL=https://…". Empty (the
// default for source builds) turns cloud features off.
var DefaultAPIURL = ""

// APIURL is the API to use: $VETROLOG_CLOUD_API_URL (for self-hosted or
// local servers), else DefaultAPIURL. "off" turns cloud features off.
func APIURL() string {
	if v := strings.TrimSpace(os.Getenv("VETROLOG_CLOUD_API_URL")); v != "" {
		if strings.EqualFold(v, "off") {
			return ""
		}
		return v
	}
	return DefaultAPIURL
}
