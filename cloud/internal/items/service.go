// Package items stores encrypted items and serves changes: the sync API.
//
// Every write takes the vault row lock and bumps its seq, so revisions are
// gap-free and commit in order: a client reading "changes since N" never
// skips one. The server never sees plaintext; it checks sizes, quotas,
// revisions and that each envelope's declared key version is current.
//
// To let Neon sleep, the newest seq of each vault is kept in memory: a poll
// that has nothing new is answered without touching the database. This
// assumes one API instance writes to the database (the free deployment);
// with several, set ChangeCache to false.
package items

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"vetrolog/cloud/internal/auth"
	"vetrolog/cloud/protocol"
)

// Retention of deleted items and old idempotency keys.
const (
	tombstoneTTL   = 90 * 24 * time.Hour
	idempotencyTTL = 24 * time.Hour
	maintainEvery  = 24 * time.Hour
	pageItems      = 200
	pageBytes      = 4 << 20
	maxVersions    = 50 // per history request
)

var (
	errNotFound      = auth.Fail(http.StatusNotFound, protocol.CodeNotFound, "No such vault.")
	errItemNotFound  = auth.Fail(http.StatusNotFound, protocol.CodeNotFound, "No such item.")
	errNotApproved   = auth.Fail(http.StatusForbidden, protocol.CodeDeviceNotApproved, "This device is waiting for approval.")
	errResync        = auth.Fail(http.StatusGone, protocol.CodeResyncRequired, "This device has been offline for a long time; it will download everything again.")
	errStaleKey      = auth.Fail(http.StatusConflict, protocol.CodeStaleKeyVersion, "The vault key changed. Reload keys and try again.")
	typeRe           = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	idempotencyKeyRe = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,128}$`)
)

func invalid(detail string) error {
	return auth.Fail(http.StatusBadRequest, protocol.CodeInvalidRequest, detail)
}

// Options configure the service.
type Options struct {
	Limits      protocol.Limits
	ChangeCache bool // answer idle polls from memory (one API instance only)
}

// vaultState is what the cache knows about a vault.
type vaultState struct {
	owner      string
	seq        int64
	keyVersion int
	rotating   bool
}

// Service is the sync API.
type Service struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	opts Options
	now  func() time.Time

	mu     sync.Mutex
	vaults map[string]vaultState
}

// NewService returns the service.
func NewService(pool *pgxpool.Pool, log *slog.Logger, opts Options) *Service {
	return &Service{pool: pool, log: log, opts: opts, now: time.Now, vaults: map[string]vaultState{}}
}

// Forget drops a vault from the cache (after its keys rotate).
func (s *Service) Forget(vaultID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.vaults, vaultID)
}

func (s *Service) remember(id string, v vaultState) {
	if !s.opts.ChangeCache {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.vaults[id] = v
}

func (s *Service) cached(id string) (vaultState, bool) {
	if !s.opts.ChangeCache {
		return vaultState{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.vaults[id]
	return v, ok
}

func checkAccess(p *auth.Principal) error {
	if p.DeviceStatus != protocol.DeviceActive {
		return errNotApproved
	}
	return nil
}

type vaultRow struct {
	vaultState
	purgedSeq    int64
	maintainedAt time.Time
}

func (s *Service) loadVault(ctx context.Context, q pgx.Tx, p *auth.Principal, id string, lock bool) (*vaultRow, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, errNotFound
	}
	sql := `SELECT coalesce(owner_user_id::text, ''), seq, current_key_version, rotating, purged_seq, maintained_at
		FROM app.vaults WHERE id = $1`
	if lock {
		sql += " FOR UPDATE"
	}
	var v vaultRow
	err := q.QueryRow(ctx, sql, id).Scan(&v.owner, &v.seq, &v.keyVersion, &v.rotating, &v.purgedSeq, &v.maintainedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	if v.owner != p.UserID {
		return nil, errNotFound
	}
	return &v, nil
}

func (s *Service) tx(ctx context.Context, opts pgx.TxOptions, fn func(pgx.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

const itemColumns = "id::text, item_type, rev, key_version, ciphertext, deleted, coalesce(updated_by::text, ''), updated_at"

func scanItem(r pgx.Row) (protocol.Item, error) {
	var it protocol.Item
	err := r.Scan(&it.ID, &it.Type, &it.Rev, &it.KeyVersion, &it.Ciphertext, &it.Deleted, &it.UpdatedBy, &it.UpdatedAt)
	return it, err
}

// Changes returns the items changed after seq since. An idle poll (nothing
// new) is answered from memory.
func (s *Service) Changes(ctx context.Context, p *auth.Principal, vaultID string, since int64) (*protocol.Changes, error) {
	if err := checkAccess(p); err != nil {
		return nil, err
	}
	if since < 0 {
		return nil, invalid("since must not be negative.")
	}
	if v, ok := s.cached(vaultID); ok {
		if v.owner != p.UserID {
			return nil, errNotFound
		}
		if since == v.seq {
			return &protocol.Changes{Items: []protocol.Item{}, Seq: v.seq, CurrentKeyVersion: v.keyVersion, Rotating: v.rotating}, nil
		}
	}
	out := &protocol.Changes{Items: []protocol.Item{}}
	err := s.tx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		v, err := s.loadVault(ctx, tx, p, vaultID, false)
		if err != nil {
			return err
		}
		s.remember(vaultID, v.vaultState)
		if (since > 0 && since < v.purgedSeq) || since > v.seq {
			return errResync
		}
		out.Seq, out.CurrentKeyVersion, out.Rotating = v.seq, v.keyVersion, v.rotating
		rows, err := tx.Query(ctx, "SELECT "+itemColumns+" FROM app.items WHERE vault_id = $1 AND rev > $2 ORDER BY rev LIMIT $3",
			vaultID, since, pageItems+1)
		if err != nil {
			return err
		}
		items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.Item, error) { return scanItem(r) })
		if err != nil {
			return err
		}
		size := 0
		for i, it := range items {
			size += len(it.Ciphertext)
			if i == pageItems || (i > 0 && size > pageBytes) {
				out.More = true
				break
			}
			out.Items = append(out.Items, it)
		}
		if out.More {
			out.Seq = out.Items[len(out.Items)-1].Rev
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func validateBatch(req protocol.BatchRequest, limits protocol.Limits) error {
	if len(req.Writes) == 0 || len(req.Writes) > protocol.MaxBatchWrites {
		return invalid(fmt.Sprintf("A batch has 1 to %d writes.", protocol.MaxBatchWrites))
	}
	seen := map[string]bool{}
	total := 0
	for _, w := range req.Writes {
		if _, err := uuid.Parse(w.ID); err != nil || strings.ToLower(w.ID) != w.ID {
			return invalid("Item ids are lowercase UUIDs.")
		}
		if seen[w.ID] {
			return invalid("An item appears twice in one batch.")
		}
		seen[w.ID] = true
		if len(w.Type) > protocol.MaxItemTypeLen || !typeRe.MatchString(w.Type) {
			return invalid("Invalid item type.")
		}
		if w.BaseRev < 0 {
			return invalid("base_rev must not be negative.")
		}
		if w.Deleted {
			if len(w.Ciphertext) != 0 {
				return invalid("A deletion carries no ciphertext.")
			}
			continue
		}
		if len(w.Ciphertext) == 0 {
			return invalid("Missing ciphertext.")
		}
		if limits.MaxItemBytes > 0 && len(w.Ciphertext) > limits.MaxItemBytes {
			return auth.Fail(http.StatusRequestEntityTooLarge, protocol.CodeQuotaExceeded,
				fmt.Sprintf("An item is larger than this server allows (%d KiB).", limits.MaxItemBytes>>10))
		}
		if kv, ok := protocol.EnvelopeKeyVersion(w.Ciphertext); !ok || kv != w.KeyVersion {
			return invalid("The ciphertext is not an item envelope for the declared key version.")
		}
		total += len(w.Ciphertext)
	}
	if total > protocol.MaxBatchBytes {
		return invalid("This batch is too large; send fewer items at once.")
	}
	return nil
}

// Batch applies writes in one transaction. Writes whose base revision is
// stale come back as conflicts with the current item; the rest are applied.
// With an idempotency key, a retry returns the first answer.
func (s *Service) Batch(ctx context.Context, p *auth.Principal, vaultID, idemKey string, req protocol.BatchRequest) (*protocol.BatchResult, error) {
	if err := checkAccess(p); err != nil {
		return nil, err
	}
	if idemKey != "" && !idempotencyKeyRe.MatchString(idemKey) {
		return nil, invalid("Invalid Idempotency-Key.")
	}
	if err := validateBatch(req, s.opts.Limits); err != nil {
		return nil, err
	}
	var out *protocol.BatchResult
	var state vaultState
	err := s.tx(ctx, pgx.TxOptions{}, func(tx pgx.Tx) error {
		v, err := s.loadVault(ctx, tx, p, vaultID, true)
		if err != nil {
			return err
		}
		if idemKey != "" {
			var raw []byte
			err := tx.QueryRow(ctx, "SELECT response FROM app.idempotency_keys WHERE user_id = $1 AND key = $2",
				p.UserID, vaultID+"/"+idemKey).Scan(&raw)
			if err == nil {
				out = &protocol.BatchResult{}
				state = v.vaultState
				return json.Unmarshal(raw, out)
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		for _, w := range req.Writes {
			if !w.Deleted && w.KeyVersion != v.keyVersion {
				return errStaleKey
			}
		}
		res, err := s.apply(ctx, tx, p, vaultID, v, req.Writes)
		if err != nil {
			return err
		}
		out, state = res, v.vaultState
		if v.maintainedAt.Before(s.now().Add(-maintainEvery)) {
			if err := s.maintain(ctx, tx, p.UserID, vaultID); err != nil {
				return err
			}
		}
		if idemKey != "" {
			raw, err := json.Marshal(out)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO app.idempotency_keys(user_id, key, status, response) VALUES ($1, $2, 200, $3)",
				p.UserID, vaultID+"/"+idemKey, string(raw)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.remember(vaultID, state)
	return out, nil
}

type existing struct {
	typ     string
	rev     int64
	deleted bool
	size    int
}

// apply writes the batch, advancing v.seq. Caller holds the vault lock.
func (s *Service) apply(ctx context.Context, tx pgx.Tx, p *auth.Principal, vaultID string, v *vaultRow, writes []protocol.Write) (*protocol.BatchResult, error) {
	ids := make([]string, len(writes))
	for i, w := range writes {
		ids[i] = w.ID
	}
	rows, err := tx.Query(ctx, "SELECT id::text, item_type, rev, deleted, size FROM app.items WHERE vault_id = $1 AND id = ANY($2::uuid[])",
		vaultID, ids)
	if err != nil {
		return nil, err
	}
	have := map[string]existing{}
	for rows.Next() {
		var id string
		var e existing
		if err := rows.Scan(&id, &e.typ, &e.rev, &e.deleted, &e.size); err != nil {
			rows.Close()
			return nil, err
		}
		have[id] = e
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Decide each write, and the quota effect of the applied ones.
	out := &protocol.BatchResult{Results: make([]protocol.WriteResult, len(writes))}
	var conflicts []string
	apply := make([]bool, len(writes))
	countDelta, bytesDelta := 0, 0
	for i, w := range writes {
		out.Results[i].ID = w.ID
		e, exists := have[w.ID]
		if exists && e.typ != w.Type {
			return nil, invalid("An item's type cannot change.")
		}
		if w.BaseRev != e.rev { // e.rev is 0 when the item doesn't exist
			out.Results[i].Conflict = true
			if exists {
				conflicts = append(conflicts, w.ID)
			}
			continue
		}
		if w.Deleted && (!exists || e.deleted) {
			out.Results[i].Rev = e.rev // nothing to delete
			continue
		}
		apply[i] = true
		live := exists && !e.deleted
		switch {
		case w.Deleted:
			countDelta--
			bytesDelta -= e.size
		case live:
			bytesDelta += len(w.Ciphertext) - e.size
		default:
			countDelta++
			bytesDelta += len(w.Ciphertext)
		}
	}
	if countDelta > 0 || bytesDelta > 0 {
		var count, total int
		if err := tx.QueryRow(ctx, "SELECT count(*) FILTER (WHERE NOT deleted), coalesce(sum(size), 0) FROM app.items WHERE vault_id = $1",
			vaultID).Scan(&count, &total); err != nil {
			return nil, err
		}
		l := s.opts.Limits
		if (l.MaxItems > 0 && count+countDelta > l.MaxItems) || (l.MaxTotalBytes > 0 && total+bytesDelta > l.MaxTotalBytes) {
			return nil, auth.Fail(http.StatusRequestEntityTooLarge, protocol.CodeQuotaExceeded, fmt.Sprintf(
				"Your cloud storage is full (%d items, %d MiB on this server). Delete some items to keep syncing.", l.MaxItems, l.MaxTotalBytes>>20))
		}
	}

	now := s.now()
	var touched []string
	for i, w := range writes {
		if !apply[i] {
			continue
		}
		v.seq++
		rev := v.seq
		kv := w.KeyVersion
		var ct []byte
		if w.Deleted {
			kv = v.keyVersion
		} else {
			ct = w.Ciphertext
		}
		if _, err := tx.Exec(ctx, `INSERT INTO app.items(vault_id, id, item_type, rev, key_version, ciphertext, deleted, size, updated_by, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10)
			ON CONFLICT (vault_id, id) DO UPDATE SET rev = excluded.rev, key_version = excluded.key_version,
				ciphertext = excluded.ciphertext, deleted = excluded.deleted, size = excluded.size,
				updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			vaultID, w.ID, w.Type, rev, kv, ct, w.Deleted, len(ct), p.DeviceID, now); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO app.item_versions(vault_id, item_id, rev, key_version, ciphertext, deleted, updated_by, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, vaultID, w.ID, rev, kv, ct, w.Deleted, p.DeviceID, now); err != nil {
			return nil, err
		}
		out.Results[i].Rev = rev
		touched = append(touched, w.ID)
	}
	if len(touched) > 0 {
		if _, err := tx.Exec(ctx, "UPDATE app.vaults SET seq = $2 WHERE id = $1", vaultID, v.seq); err != nil {
			return nil, err
		}
		if err := s.trimHistory(ctx, tx, vaultID, touched); err != nil {
			return nil, err
		}
	}
	out.Seq = v.seq

	if len(conflicts) > 0 {
		rows, err := tx.Query(ctx, "SELECT "+itemColumns+" FROM app.items WHERE vault_id = $1 AND id = ANY($2::uuid[])", vaultID, conflicts)
		if err != nil {
			return nil, err
		}
		current, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.Item, error) { return scanItem(r) })
		if err != nil {
			return nil, err
		}
		byID := map[string]*protocol.Item{}
		for i := range current {
			byID[current[i].ID] = &current[i]
		}
		for i := range out.Results {
			if out.Results[i].Conflict {
				out.Results[i].Current = byID[out.Results[i].ID]
			}
		}
	}
	return out, nil
}

// trimHistory keeps, per item, the newest VersionsKept versions plus any
// younger than VersionDays.
func (s *Service) trimHistory(ctx context.Context, tx pgx.Tx, vaultID string, ids []string) error {
	l := s.opts.Limits
	if l.VersionsKept <= 0 {
		return nil
	}
	cutoff := s.now().Add(-time.Duration(l.VersionDays) * 24 * time.Hour)
	_, err := tx.Exec(ctx, `DELETE FROM app.item_versions v USING (
			SELECT item_id, rev, row_number() OVER (PARTITION BY item_id ORDER BY rev DESC) AS n
			FROM app.item_versions WHERE vault_id = $1 AND item_id = ANY($2::uuid[])
		) r
		WHERE v.vault_id = $1 AND v.item_id = r.item_id AND v.rev = r.rev AND r.n > $3 AND v.created_at < $4`,
		vaultID, ids, l.VersionsKept, cutoff)
	return err
}

// maintain runs the daily cleanup of one vault: tombstones past their
// retention (clients with older cursors must resync) and this user's old
// idempotency keys. Caller holds the vault lock.
func (s *Service) maintain(ctx context.Context, tx pgx.Tx, userID, vaultID string) error {
	now := s.now()
	var purged *int64
	if err := tx.QueryRow(ctx, `WITH gone AS (
			DELETE FROM app.items WHERE vault_id = $1 AND deleted AND updated_at < $2 RETURNING rev
		) SELECT max(rev) FROM gone`, vaultID, now.Add(-tombstoneTTL)).Scan(&purged); err != nil {
		return err
	}
	if purged != nil {
		if _, err := tx.Exec(ctx, "UPDATE app.vaults SET purged_seq = greatest(purged_seq, $2) WHERE id = $1", vaultID, *purged); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, "DELETE FROM app.idempotency_keys WHERE user_id = $1 AND created_at < $2", userID, now.Add(-idempotencyTTL)); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "UPDATE app.vaults SET maintained_at = $2 WHERE id = $1", vaultID, now)
	return err
}

// Versions returns an item's stored history, newest first.
func (s *Service) Versions(ctx context.Context, p *auth.Principal, vaultID, itemID string) ([]protocol.ItemVersion, error) {
	if err := checkAccess(p); err != nil {
		return nil, err
	}
	if _, err := uuid.Parse(itemID); err != nil {
		return nil, errItemNotFound
	}
	var out []protocol.ItemVersion
	err := s.tx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if _, err := s.loadVault(ctx, tx, p, vaultID, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT rev, key_version, ciphertext, deleted, coalesce(updated_by::text, ''), created_at
			FROM app.item_versions WHERE vault_id = $1 AND item_id = $2 ORDER BY rev DESC LIMIT $3`, vaultID, itemID, maxVersions)
		if err != nil {
			return err
		}
		out, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.ItemVersion, error) {
			var iv protocol.ItemVersion
			err := r.Scan(&iv.Rev, &iv.KeyVersion, &iv.Ciphertext, &iv.Deleted, &iv.UpdatedBy, &iv.CreatedAt)
			return iv, err
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errItemNotFound
	}
	return out, nil
}

// Snapshot returns every item as it was at time at, from stored history
// (deleted items, and items whose history at that time was trimmed, are
// left out).
func (s *Service) Snapshot(ctx context.Context, p *auth.Principal, vaultID string, at time.Time) (*protocol.Snapshot, error) {
	if err := checkAccess(p); err != nil {
		return nil, err
	}
	out := &protocol.Snapshot{At: at, Items: []protocol.Item{}}
	err := s.tx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		if _, err := s.loadVault(ctx, tx, p, vaultID, false); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT v.item_id::text, i.item_type, v.rev, v.key_version, v.ciphertext, v.deleted,
				coalesce(v.updated_by::text, ''), v.created_at
			FROM (SELECT DISTINCT ON (item_id) * FROM app.item_versions
				WHERE vault_id = $1 AND created_at <= $2 ORDER BY item_id, rev DESC) v
			JOIN app.items i ON i.vault_id = v.vault_id AND i.id = v.item_id
			WHERE NOT v.deleted ORDER BY v.rev`, vaultID, at)
		if err != nil {
			return err
		}
		out.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (protocol.Item, error) { return scanItem(r) })
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
