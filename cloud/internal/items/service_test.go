package items

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"vetrolog/cloud/internal/auth"
	"vetrolog/cloud/internal/keys"
	"vetrolog/cloud/internal/testutil"
	"vetrolog/cloud/protocol"
)

const clientID = "app.apps.googleusercontent.com"

type world struct {
	t      *testing.T
	pool   *pgxpool.Pool
	auth   *auth.Service
	keys   *keys.Service
	items  *Service
	google *testutil.FakeGoogle
	clock  time.Time
}

func newWorld(t *testing.T, limits protocol.Limits) *world {
	t.Helper()
	pool := testutil.Database(t)
	g := testutil.NewFakeGoogle(t)
	cfg := testutil.Config(t, clientID)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a := auth.NewService(pool, cfg, auth.NewGoogleVerifier(cfg.GoogleClientIDs, g.Issuer, g.JWKSURL), log)
	k := keys.NewService(pool, log, a.ForgetDevice)
	w := &world{t: t, pool: pool, auth: a, keys: k, google: g, clock: time.Now().UTC().Truncate(time.Second)}
	w.items = NewService(pool, log, Options{Limits: limits, ChangeCache: true})
	w.items.now = func() time.Time { return w.clock }
	k.OnVaultChanged(w.items.Forget)
	return w
}

type dev struct {
	w       *world
	sign    ed25519.PrivateKey
	session *protocol.Session
	vault   string
}

func (w *world) signIn(sub string) *dev {
	w.t.Helper()
	ctx := context.Background()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	enc := make([]byte, protocol.EncPublicKeySize)
	_, _ = rand.Read(enc)
	n, _ := w.auth.Nonce(ctx)
	s, err := w.auth.SignInWithGoogle(ctx, protocol.GoogleSignInRequest{
		IDToken: w.google.IDToken(w.t, sub, clientID, n.Nonce, nil), NonceID: n.NonceID,
		Device: protocol.DeviceRegistration{Name: sub, Platform: "linux", Surface: "desktop", EncPublicKey: enc, SignPublicKey: pub},
	})
	if err != nil {
		w.t.Fatal(err)
	}
	return &dev{w: w, sign: priv, session: s}
}

func (d *dev) p() *auth.Principal {
	d.w.auth.ForgetDevice(d.session.Device.ID)
	p, err := d.w.auth.Authenticate(context.Background(), "Bearer "+d.session.AccessToken)
	if err != nil {
		d.w.t.Fatal(err)
	}
	return p
}

func (d *dev) grant(vault string, version int, typ, id string) protocol.WrappedGrant {
	wrapped := append([]byte("VW\x01\x01"), make([]byte, 1100)...)
	_, _ = rand.Read(wrapped[4:])
	g := protocol.WrappedGrant{VaultID: vault, KeyVersion: version, GranteeType: typ, GranteeID: id, WrappedKey: wrapped}
	g.Signature = ed25519.Sign(d.sign, protocol.GrantStatement(g))
	return g
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// setup sets up encryption (one personal vault) from d.
func (d *dev) setup() string {
	d.w.t.Helper()
	d.vault = uuid.Must(uuid.NewV7()).String()
	rpub, _, _ := ed25519.GenerateKey(rand.Reader)
	if err := d.w.keys.Setup(context.Background(), d.p(), protocol.CryptoSetupRequest{
		AccountEncPublicKey: randBytes(protocol.EncPublicKeySize), AccountSignPublicKey: randBytes(32),
		RecoveryKEMPublicKey: randBytes(protocol.EncPublicKeySize), RecoveryAuthPublicKey: rpub,
		VaultID: d.vault,
		Grants: []protocol.WrappedGrant{
			d.grant(d.vault, 1, protocol.GranteeDevice, d.session.Device.ID),
			d.grant(d.vault, 1, protocol.GranteeRecovery, d.session.User.ID),
		},
	}); err != nil {
		d.w.t.Fatal(err)
	}
	return d.vault
}

// envelope is a fake item envelope (the server only reads its header).
func envelope(kv, size int) []byte {
	b := []byte{'V', 'L', 1, 1}
	b = binary.BigEndian.AppendUint32(b, uint32(kv))
	return append(b, randBytes(size)...)
}

func put(id string, base int64, kv int) protocol.Write {
	return protocol.Write{ID: id, Type: protocol.TypeConnection, BaseRev: base, KeyVersion: kv, Ciphertext: envelope(kv, 100)}
}

func newID() string { return uuid.Must(uuid.NewV7()).String() }

func code(err error) string {
	var ae *auth.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	if err == nil {
		return ""
	}
	return "internal: " + err.Error()
}

func (d *dev) batch(idem string, writes ...protocol.Write) (*protocol.BatchResult, error) {
	return d.w.items.Batch(context.Background(), d.p(), d.vault, idem, protocol.BatchRequest{Writes: writes})
}

func (d *dev) changes(since int64) (*protocol.Changes, error) {
	return d.w.items.Changes(context.Background(), d.p(), d.vault, since)
}

var big = protocol.Limits{MaxItems: 1000, MaxItemBytes: 64 << 10, MaxTotalBytes: 10 << 20, VersionsKept: 10, VersionDays: 14}

func TestWritesChangesAndConflicts(t *testing.T) {
	w := newWorld(t, big)
	ann := w.signIn("ann")
	ann.setup()
	a, b := newID(), newID()

	res, err := ann.batch("", put(a, 0, 1), put(b, 0, 1))
	if err != nil || res.Seq != 2 || res.Results[0].Rev != 1 || res.Results[1].Rev != 2 {
		t.Fatalf("create: %+v %v", res, err)
	}
	c, err := ann.changes(0)
	if err != nil || len(c.Items) != 2 || c.Seq != 2 || c.Items[0].ID != a || c.Items[0].UpdatedBy != ann.session.Device.ID {
		t.Fatalf("changes: %+v %v", c, err)
	}

	// An update from the right base applies; one from a stale base conflicts.
	res, err = ann.batch("", put(a, 1, 1))
	if err != nil || res.Results[0].Rev != 3 {
		t.Fatalf("update: %+v %v", res, err)
	}
	stale := put(a, 1, 1)
	res, err = ann.batch("", stale, put(b, 2, 1))
	if err != nil || !res.Results[0].Conflict || res.Results[0].Current == nil || res.Results[0].Current.Rev != 3 ||
		res.Results[1].Conflict || res.Results[1].Rev != 4 {
		t.Fatalf("stale update: %+v %v", res, err)
	}
	// Creating an id that exists is a conflict too.
	if res, _ := ann.batch("", put(b, 0, 1)); !res.Results[0].Conflict {
		t.Fatal("create over an existing item applied")
	}

	// Deleting leaves a tombstone in the changes.
	res, err = ann.batch("", protocol.Write{ID: a, Type: protocol.TypeConnection, BaseRev: 3, Deleted: true})
	if err != nil || res.Results[0].Rev != 5 {
		t.Fatalf("delete: %+v %v", res, err)
	}
	c, _ = ann.changes(4)
	if len(c.Items) != 1 || !c.Items[0].Deleted || c.Items[0].Ciphertext != nil {
		t.Fatalf("tombstone: %+v", c.Items)
	}

	// Type is immutable; envelopes must match the declared key version.
	wrongType := put(b, 4, 1)
	wrongType.Type = protocol.TypeSavedQuery
	if _, err := ann.batch("", wrongType); code(err) != protocol.CodeInvalidRequest {
		t.Fatalf("type change: %v", err)
	}
	mismatch := put(b, 4, 1)
	mismatch.Ciphertext = envelope(2, 10)
	if _, err := ann.batch("", mismatch); code(err) != protocol.CodeInvalidRequest {
		t.Fatalf("envelope key version mismatch: %v", err)
	}
	if _, err := ann.batch("", put(b, 4, 2)); code(err) != protocol.CodeStaleKeyVersion {
		t.Fatalf("future key version: %v", err)
	}

	// Another account can't see the vault; a pending device can't either.
	bob := w.signIn("bob")
	if _, err := w.items.Changes(context.Background(), bob.p(), ann.vault, 0); code(err) != protocol.CodeNotFound {
		t.Fatalf("other account: %v", err)
	}
	ann2 := w.signIn("ann")
	if _, err := w.items.Changes(context.Background(), ann2.p(), ann.vault, 0); code(err) != protocol.CodeDeviceNotApproved {
		t.Fatalf("pending device: %v", err)
	}
	if _, err := ann.changes(99); code(err) != protocol.CodeResyncRequired {
		t.Fatalf("cursor ahead of the server: %v", err)
	}
}

func TestIdempotentRetry(t *testing.T) {
	w := newWorld(t, big)
	ann := w.signIn("ann")
	ann.setup()
	write := put(newID(), 0, 1)
	r1, err := ann.batch("retry-key-0001", write)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := ann.batch("retry-key-0001", write)
	if err != nil || r2.Seq != r1.Seq || r2.Results[0].Rev != r1.Results[0].Rev || r2.Results[0].Conflict {
		t.Fatalf("retry: %+v vs %+v (%v)", r2, r1, err)
	}
	if c, _ := ann.changes(0); c.Seq != 1 {
		t.Fatalf("retry applied twice: seq %d", c.Seq)
	}
	if _, err := ann.batch("bad key", write); code(err) != protocol.CodeInvalidRequest {
		t.Fatalf("bad idempotency key: %v", err)
	}
}

func TestQuota(t *testing.T) {
	w := newWorld(t, protocol.Limits{MaxItems: 2, MaxItemBytes: 1000, MaxTotalBytes: 100000, VersionsKept: 10})
	ann := w.signIn("ann")
	ann.setup()
	a := newID()
	if _, err := ann.batch("", put(a, 0, 1), put(newID(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := ann.batch("", put(newID(), 0, 1)); code(err) != protocol.CodeQuotaExceeded {
		t.Fatalf("third item: %v", err)
	}
	huge := put(newID(), 0, 1)
	huge.Ciphertext = envelope(1, 2000)
	if _, err := ann.batch("", huge); code(err) != protocol.CodeQuotaExceeded {
		t.Fatalf("oversized item: %v", err)
	}
	// Deleting frees room, and updates don't count as new items.
	if _, err := ann.batch("", protocol.Write{ID: a, Type: protocol.TypeConnection, BaseRev: 1, Deleted: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := ann.batch("", put(newID(), 0, 1)); err != nil {
		t.Fatalf("after delete: %v", err)
	}
}

func TestHistoryAndSnapshot(t *testing.T) {
	w := newWorld(t, protocol.Limits{MaxItems: 100, MaxItemBytes: 1000, MaxTotalBytes: 100000, VersionsKept: 2, VersionDays: 1})
	ann := w.signIn("ann")
	ann.setup()
	id := newID()
	t0 := w.clock
	var revs []int64
	base := int64(0)
	for i := 0; i < 4; i++ {
		w.clock = t0.Add(time.Duration(i) * 48 * time.Hour)
		res, err := ann.batch("", put(id, base, 1))
		if err != nil {
			t.Fatal(err)
		}
		base = res.Results[0].Rev
		revs = append(revs, base)
	}
	// Versions older than a day beyond the newest two are trimmed.
	vs, err := w.items.Versions(context.Background(), ann.p(), ann.vault, id)
	if err != nil || len(vs) != 2 || vs[0].Rev != revs[3] || vs[1].Rev != revs[2] {
		t.Fatalf("history: %+v %v", vs, err)
	}
	snap, err := w.items.Snapshot(context.Background(), ann.p(), ann.vault, t0.Add(100*time.Hour))
	if err != nil || len(snap.Items) != 1 || snap.Items[0].Rev != revs[2] {
		t.Fatalf("snapshot: %+v %v", snap, err)
	}
	if _, err := w.items.Versions(context.Background(), ann.p(), ann.vault, newID()); code(err) != protocol.CodeNotFound {
		t.Fatalf("unknown item: %v", err)
	}
}

func TestTombstonePurgeForcesResync(t *testing.T) {
	w := newWorld(t, big)
	ann := w.signIn("ann")
	ann.setup()
	id := newID()
	if _, err := ann.batch("", put(id, 0, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := ann.batch("", protocol.Write{ID: id, Type: protocol.TypeConnection, BaseRev: 1, Deleted: true}); err != nil {
		t.Fatal(err)
	}
	// 91 days later, the next write runs the daily cleanup.
	w.clock = w.clock.Add(91 * 24 * time.Hour)
	if _, err := ann.batch("", put(newID(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := ann.changes(1); code(err) != protocol.CodeResyncRequired {
		t.Fatalf("cursor before the purge: %v", err)
	}
	c, err := ann.changes(0)
	if err != nil || len(c.Items) != 1 || c.Items[0].Deleted {
		t.Fatalf("full resync: %+v %v", c, err)
	}
}

// Concurrent writers get gap-free, ordered revisions, so a reader that saw
// seq N never misses a change at or below N.
func TestConcurrentWritesAreGapFree(t *testing.T) {
	w := newWorld(t, big)
	ann := w.signIn("ann")
	ann.setup()
	const n = 20
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := ann.batch("", put(newID(), 0, 1))
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	c, err := ann.changes(0)
	if err != nil || c.Seq != n || len(c.Items) != n {
		t.Fatalf("seq %d, %d items, %v", c.Seq, len(c.Items), err)
	}
	revs := make([]int, n)
	for i, it := range c.Items {
		revs[i] = int(it.Rev)
	}
	if !sort.IntsAreSorted(revs) || revs[0] != 1 || revs[n-1] != n {
		t.Fatalf("revisions %v", revs)
	}
}

// An idle poll is answered from memory: it works even when the database
// row is gone (it never asked).
func TestIdlePollDoesNotTouchDatabase(t *testing.T) {
	w := newWorld(t, big)
	ann := w.signIn("ann")
	ann.setup()
	if _, err := ann.batch("", put(newID(), 0, 1)); err != nil {
		t.Fatal(err)
	}
	p := ann.p()
	if _, err := w.pool.Exec(context.Background(), "UPDATE app.vaults SET seq = 99 WHERE id = $1", ann.vault); err != nil {
		t.Fatal(err)
	}
	c, err := w.items.Changes(context.Background(), p, ann.vault, 1)
	if err != nil || c.Seq != 1 || len(c.Items) != 0 {
		t.Fatalf("idle poll: %+v %v (should come from memory)", c, err)
	}
	other := w.signIn("zed")
	if _, err := w.items.Changes(context.Background(), other.p(), ann.vault, 1); code(err) != protocol.CodeNotFound {
		t.Fatalf("cache leaks another account's vault: %v", err)
	}
}

func TestKeyRotation(t *testing.T) {
	w := newWorld(t, big)
	ctx := context.Background()
	ann := w.signIn("ann")
	ann.setup()
	a, b := newID(), newID()
	if _, err := ann.batch("", put(a, 0, 1), put(b, 0, 1)); err != nil {
		t.Fatal(err)
	}
	// A second device, approved, then removed.
	desk := w.signIn("ann")
	if err := w.keys.Approve(ctx, ann.p(), desk.session.Device.ID, protocol.ApproveDeviceRequest{
		Grants: []protocol.WrappedGrant{ann.grant(ann.vault, 1, protocol.GranteeDevice, desk.session.Device.ID)},
	}); err != nil {
		t.Fatal(err)
	}
	if r, err := w.keys.Revoke(ctx, ann.p(), desk.session.Device.ID); err != nil || !r.RotationRequired {
		t.Fatalf("revoke: %+v %v", r, err)
	}

	chain := envelope(2, 60)
	toMe := ann.grant(ann.vault, 2, protocol.GranteeDevice, ann.session.Device.ID)
	toRecovery := ann.grant(ann.vault, 2, protocol.GranteeRecovery, ann.session.User.ID)
	toRevoked := ann.grant(ann.vault, 2, protocol.GranteeDevice, desk.session.Device.ID)
	for name, req := range map[string]protocol.RotationBeginRequest{
		"to the removed device": {NewKeyVersion: 2, Chain: chain, Grants: []protocol.WrappedGrant{toMe, toRecovery, toRevoked}},
		"without recovery":      {NewKeyVersion: 2, Chain: chain, Grants: []protocol.WrappedGrant{toMe}},
		"skipping a version":    {NewKeyVersion: 3, Chain: envelope(3, 60), Grants: []protocol.WrappedGrant{toMe, toRecovery}},
		"chain under old key":   {NewKeyVersion: 2, Chain: envelope(1, 60), Grants: []protocol.WrappedGrant{toMe, toRecovery}},
		"swapped recovery grant": {NewKeyVersion: 2, Chain: chain, Grants: []protocol.WrappedGrant{toMe, func() protocol.WrappedGrant {
			g := toRecovery
			g.WrappedKey = append([]byte(nil), g.WrappedKey...)
			g.WrappedKey[9] ^= 1
			return g
		}()}},
	} {
		if err := w.keys.BeginRotation(ctx, ann.p(), ann.vault, req); err == nil {
			t.Errorf("rotation %s accepted", name)
		}
	}

	c, _ := ann.changes(0) // warm the cache with version 1
	if err := w.keys.BeginRotation(ctx, ann.p(), ann.vault, protocol.RotationBeginRequest{
		NewKeyVersion: 2, Chain: chain, Grants: []protocol.WrappedGrant{toMe, toRecovery},
	}); err != nil {
		t.Fatal(err)
	}
	if c2, _ := ann.changes(c.Seq); c2.CurrentKeyVersion != 2 || !c2.Rotating {
		t.Fatalf("cache not refreshed after rotation: %+v", c2)
	}
	if err := w.keys.BeginRotation(ctx, ann.p(), ann.vault, protocol.RotationBeginRequest{
		NewKeyVersion: 3, Chain: envelope(3, 60), Grants: []protocol.WrappedGrant{toMe, toRecovery},
	}); code(err) != protocol.CodeRotationInProgress {
		t.Fatalf("second rotation: %v", err)
	}
	// Old-key writes are refused; commit waits for every item.
	if _, err := ann.batch("", put(a, 1, 1)); code(err) != protocol.CodeStaleKeyVersion {
		t.Fatalf("old-key write: %v", err)
	}
	if _, err := ann.batch("", put(a, 1, 2)); err != nil {
		t.Fatal(err)
	}
	if err := w.keys.CommitRotation(ctx, ann.p(), ann.vault); code(err) != protocol.CodeRotationIncomplete {
		t.Fatalf("early commit: %v", err)
	}
	if _, err := ann.batch("", put(b, 2, 2)); err != nil {
		t.Fatal(err)
	}
	if err := w.keys.CommitRotation(ctx, ann.p(), ann.vault); err != nil {
		t.Fatal(err)
	}
	k, err := w.keys.Keys(ctx, ann.p())
	if err != nil || len(k.KeyChain) != 1 || k.KeyChain[0].KeyVersion != 1 || k.Vaults[0].CurrentKeyVersion != 2 || k.Vaults[0].Rotating {
		t.Fatalf("keys after rotation: %+v %v", k, err)
	}
}
