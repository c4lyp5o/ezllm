package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/c4lyp5o/ezllm/internal/provider"
)

// ErrNotFound is returned for missing rows (accounts, keys, models).
var ErrNotFound = errors.New("store: not found")

// ErrTokenExpired is distinct from ErrNotFound so the HTTP layer can say
// "token expired" instead of the generic invalid-token message.
var ErrTokenExpired = errors.New("store: token expired")

// KeyPick is a decrypted key plus the identity the ledger records.
// Plaintext must never be logged.
type KeyPick struct {
	ID        int64
	Hint      string
	Plaintext string
}

// ── accounts ────────────────────────────────────────────────────────────────

// AccountByNamespace returns the account registered under a namespace.
func (d *DB) AccountByNamespace(ctx context.Context, ns string) (*provider.Account, error) {
	row := d.r.QueryRowContext(ctx, `
SELECT id, name, namespace, kind, base_url, enabled, requires_session_header,
       COALESCE(custom_headers,''), COALESCE(probe_delay_ms,400),
       COALESCE(rate_limit,0), COALESCE(rate_window,''),
       COALESCE(usage_convention,'auto'), COALESCE(max_context_tokens,0),
       COALESCE(management_key_plain,'')
FROM accounts WHERE namespace = ?`, ns)
	var (
		a             provider.Account
		kind          string
		enabled       int
		needsSession  int
		customHeaders string
		probeDelay    int
		rateLimit     int64
		rateWindow    string
		mgmtKey       string
	)
	if err := row.Scan(&a.ID, &a.Name, &a.Namespace, &kind, &a.BaseURL, &enabled,
		&needsSession, &customHeaders, &probeDelay, &rateLimit, &rateWindow,
		&a.UsageConvention, &a.MaxContextTokens, &mgmtKey); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	k, err := provider.ParseKind(kind)
	if err != nil {
		return nil, err
	}
	a.Kind = k
	a.Enabled = enabled == 1
	a.RequiresSessionHeader = needsSession == 1
	a.ProbeDelay = time.Duration(probeDelay) * time.Millisecond
	a.RateLimit, a.RateWindow = accountRate(rateLimit, rateWindow)
	if customHeaders != "" {
		var h map[string]string
		if err := json.Unmarshal([]byte(customHeaders), &h); err == nil {
			a.CustomHeaders = h
		}
	}
	mgmtKey = d.openManagementKey(mgmtKey)
	a.ManagementKey = mgmtKey
	return &a, nil
}

// AccountByID returns an account by primary key.
func (d *DB) AccountByID(ctx context.Context, id int64) (*provider.Account, error) {
	row := d.r.QueryRowContext(ctx, `
SELECT id, name, namespace, kind, base_url, enabled, requires_session_header,
       COALESCE(custom_headers,''), COALESCE(probe_delay_ms,400),
       COALESCE(rate_limit,0), COALESCE(rate_window,''),
       COALESCE(usage_convention,'auto'), COALESCE(notes,''),
       COALESCE(max_context_tokens,0), COALESCE(management_key_plain,''),
       COALESCE(quota_mode,'probe'), COALESCE(cap_window,'monthly'), COALESCE(cap_tokens,0)
FROM accounts WHERE id = ?`, id)
	var (
		a             provider.Account
		kind          string
		enabled       int
		needsSession  int
		customHeaders string
		probeDelay    int
		rateLimit     int64
		rateWindow    string
		mgmtKey       string
	)
	if err := row.Scan(&a.ID, &a.Name, &a.Namespace, &kind, &a.BaseURL, &enabled,
		&needsSession, &customHeaders, &probeDelay, &rateLimit, &rateWindow, &a.UsageConvention,
		&a.Notes, &a.MaxContextTokens, &mgmtKey, &a.QuotaMode, &a.CapWindow, &a.CapTokens); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	k, err := provider.ParseKind(kind)
	if err != nil {
		return nil, err
	}
	a.Kind = k
	a.Enabled = enabled == 1
	a.RequiresSessionHeader = needsSession == 1
	a.ProbeDelay = time.Duration(probeDelay) * time.Millisecond
	a.RateLimit, a.RateWindow = accountRate(rateLimit, rateWindow)
	if customHeaders != "" {
		var h map[string]string
		if err := json.Unmarshal([]byte(customHeaders), &h); err == nil {
			a.CustomHeaders = h
		}
	}
	mgmtKey = d.openManagementKey(mgmtKey)
	a.ManagementKey = mgmtKey
	return &a, nil
}

// ── keys ────────────────────────────────────────────────────────────────────

// PickKey returns the first enabled, non-cooled-down key for an account.
func (d *DB) PickKey(ctx context.Context, accountID int64) (KeyPick, error) {
	keys, err := d.pickKeys(ctx, accountID, 1)
	if err != nil {
		return KeyPick{}, err
	}
	return keys[0], nil
}

// PickKeys returns every enabled, non-cooled-down key for an account, oldest
// first (at most maxRotationKeys). The router rotates through them so one
// account's traffic is spread over all its keys. ErrNotFound when none is usable.
func (d *DB) PickKeys(ctx context.Context, accountID int64) ([]KeyPick, error) {
	return d.pickKeys(ctx, accountID, maxRotationKeys)
}

// maxRotationKeys bounds how many keys one account contributes to a request's
// candidate list: each key is a separate attempt, and the request's attempt
// budget is shared by every hop.
const maxRotationKeys = 8

func (d *DB) pickKeys(ctx context.Context, accountID int64, limit int) ([]KeyPick, error) {
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	rows, err := d.r.QueryContext(ctx, `
SELECT k.id, k.key_hint, k.key_plain
FROM provider_keys k
LEFT JOIN key_cooldowns c ON c.provider_key_id = k.id
WHERE k.account_id = ? AND k.enabled = 1
  AND (c.until_ts IS NULL OR c.until_ts <= ?)
ORDER BY k.id
LIMIT ?`, accountID, now, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KeyPick
	for rows.Next() {
		var p KeyPick
		if err := rows.Scan(&p.ID, &p.Hint, &p.Plaintext); err != nil {
			return nil, err
		}
		if d.crypto != nil && strings.HasPrefix(p.Plaintext, cryptoPrefix) {
			dec, err := d.crypto.Decrypt(p.Plaintext)
			if err != nil {
				return nil, err
			}
			p.Plaintext = dec
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	return out, nil
}

// UpdateKeyPlain replaces a provider_keys row's plaintext credential. The
// gemini-web cookie rotator uses it to persist a rotated __Secure-1PSIDTS
// pair; the hint must be refreshed alongside (first line of the key).
func (d *DB) UpdateKeyPlain(ctx context.Context, keyID int64, plaintext string) error {
	hint := KeyHint(plaintext)
	stored := plaintext
	if d.crypto != nil {
		enc, err := d.crypto.Encrypt(plaintext)
		if err != nil {
			return err
		}
		stored = enc
	}
	_, err := d.w.ExecContext(ctx, `
UPDATE provider_keys SET key_plain = ?, key_hint = ? WHERE id = ?`, stored, hint, keyID)
	return err
}

// UpsertAccount inserts or updates an account, returning its id.
func (d *DB) UpsertAccount(ctx context.Context, a provider.Account) (int64, error) {
	if _, err := provider.ParseKind(string(a.Kind)); err != nil {
		return 0, err
	}
	var ch string
	if len(a.CustomHeaders) > 0 {
		b, err := json.Marshal(a.CustomHeaders)
		if err != nil {
			return 0, err
		}
		ch = string(b)
	}
	probe := a.ProbeDelay.Milliseconds()
	if probe <= 0 {
		probe = 400
	}
	var id int64
	err := d.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
INSERT INTO accounts (name, namespace, kind, base_url, enabled, requires_session_header,
                      quota_mode, custom_headers, probe_delay_ms)
VALUES (?,?,?,?,?,?,?,?,?)
ON CONFLICT(namespace) DO UPDATE SET
  name=excluded.name, kind=excluded.kind, base_url=excluded.base_url,
  enabled=excluded.enabled, requires_session_header=excluded.requires_session_header,
  custom_headers=excluded.custom_headers, probe_delay_ms=excluded.probe_delay_ms,
  updated_at=strftime('%Y-%m-%dT%H:%M:%fZ','now')`,
			a.Name, a.Namespace, string(a.Kind), a.BaseURL, boolToInt(a.Enabled),
			boolToInt(a.RequiresSessionHeader), orDefault(a.QuotaMode, "probe"), ch, probe)
		if err != nil {
			return err
		}
		// LastInsertId is unreliable on the ON CONFLICT DO UPDATE path (SQLite
		// reports 0 when no new row was created), so always resolve the id by
		// its unique namespace. Boot seeding hit this as "store: not found".
		return tx.QueryRowContext(ctx, `SELECT id FROM accounts WHERE namespace=?`, a.Namespace).Scan(&id)
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// SeedAccount adds an account from config.yaml unless its namespace or name is
// already taken, and reports whether it did. An existing account is the
// dashboard's: nothing about it changes.
func (d *DB) SeedAccount(ctx context.Context, a provider.Account) (bool, error) {
	var taken bool
	if err := d.w.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE namespace=? OR name=?)`, a.Namespace, a.Name).Scan(&taken); err != nil || taken {
		return false, err
	}
	_, err := d.UpsertAccount(ctx, a)
	return err == nil, err
}

// AddKey stores a provider key in plaintext by explicit operator choice.
// Callers MUST have tested it first (the registration flow does); this only persists.
func (d *DB) AddKey(ctx context.Context, accountID int64, label, plaintext string) (int64, string, error) {
	if strings.TrimSpace(plaintext) == "" {
		return 0, "", errors.New("store: empty api key")
	}
	hint := KeyHint(plaintext)
	stored := plaintext
	if d.crypto != nil {
		enc, err := d.crypto.Encrypt(plaintext)
		if err != nil {
			return 0, "", err
		}
		stored = enc
	}
	var id int64
	err := d.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
INSERT INTO provider_keys (account_id, label, key_hint, key_plain, enabled)
VALUES (?,?,?,?,1)`, accountID, label, hint, stored)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, hint, err
}

// migrateEncryptProviderKeys rewrites legacy plaintext provider_keys rows to
// encrypted form when a master key is configured. Idempotent: already-encrypted
// rows (cryptoPrefix) are skipped. Kept as the named entry point for the
// provider-keys column; migrateEncryptSecrets covers every secret column.
func (d *DB) migrateEncryptProviderKeys(ctx context.Context) error {
	return d.migrateEncryptColumn(ctx, "provider_keys", "key_plain", false, true)
}

// migrateEncryptSecrets seals every secret column that can hold plaintext
// written before a master key was configured. Until this ran at boot, only
// provider_keys migrated; the management key and notification channel
// secrets encrypted on write only, so enabling a master key left them in
// plaintext indefinitely.
//
// Unlike provider_keys, an undecryptable ciphertext here does NOT fail the
// boot: the lazy readers (openManagementKey/openSecrets) already error
// per-row, and one channel sealed under a rotated-out key must not brick
// the whole gateway. Plaintext is still sealed; only the hard verify is
// scoped to provider keys, preserving the pre-existing boot contract
// (TestRotateMasterKeyIsAllOrNothing relies on Open succeeding with the old
// key when a channel row is foreign-sealed).
func (d *DB) migrateEncryptSecrets(ctx context.Context) error {
	if err := d.migrateEncryptColumn(ctx, "accounts", "management_key_plain", true, false); err != nil {
		return err
	}
	return d.migrateEncryptColumn(ctx, "notification_channels", "secrets", true, false)
}

// migrateEncryptColumn rewrites plaintext values in table.column to
// encrypted form. table/column are internal constants, never user input.
// skipEmpty leaves NULL/” untouched instead of encrypting the empty string.
// verifyExisting fails when an already-encrypted value will not decrypt
// under the configured key (provider keys: a wrong master key must fail
// the boot); without it such rows are left untouched for their lazy
// readers to report.
func (d *DB) migrateEncryptColumn(ctx context.Context, table, column string, skipEmpty, verifyExisting bool) error {
	if d.crypto == nil {
		return nil
	}
	q := fmt.Sprintf(`SELECT id, %s FROM %s`, column, table)
	if skipEmpty {
		q += fmt.Sprintf(` WHERE %s IS NOT NULL AND %s <> ''`, column, column)
	}
	rows, err := d.r.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	defer rows.Close()
	type row struct {
		id    int64
		plain string
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.plain); err != nil {
			return err
		}
		if strings.HasPrefix(r.plain, cryptoPrefix) {
			if verifyExisting {
				if _, err := d.crypto.Decrypt(r.plain); err != nil {
					return fmt.Errorf("store: cannot decrypt %s.%s row %d — wrong master key? %w", table, column, r.id, err)
				}
			}
			continue
		}
		pending = append(pending, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	upd := fmt.Sprintf(`UPDATE %s SET %s = ? WHERE id = ?`, table, column)
	for _, r := range pending {
		enc, err := d.crypto.Encrypt(r.plain)
		if err != nil {
			return err
		}
		if err := d.WithWriteTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, upd, enc, r.id)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// UpsertModels replaces an account's catalog snapshot.
func (d *DB) UpsertModels(ctx context.Context, accountID int64, models []provider.ModelInfo) error {
	return d.WithWriteTx(ctx, func(tx *sql.Tx) error {
		// The sync replaces the catalog wholesale, which would wipe everything
		// the vendor catalog cannot supply: the operator's PIN and the PROBED
		// protocol capability. Snapshot both, then restore those models the new
		// catalog still lists. Without the capability half, every catalog
		// refresh (including the one at boot) resets capability to "untested"
		// and the router goes back to dialling hops it has already proved
		// incompatible with that surface.
		type modelState struct {
			pin                        sql.NullString
			chat, anthropic, responses sql.NullInt64
			testedAt                   sql.NullString
			source, note               sql.NullString
			// The learned reasoning vocabulary is the same class of fact: the
			// vendor catalog cannot supply it, so a wholesale refresh would
			// reset the clamp to "unknown" on every boot.
			vocab    sql.NullString
			required sql.NullInt64
		}
		prior := map[string]modelState{}
		prows, err := tx.QueryContext(ctx, `
SELECT model_id, proto_pin, proto_chat, proto_anthropic, proto_responses, proto_tested_at,
       proto_source, proto_note, reasoning_vocab, reasoning_required
FROM models WHERE account_id=?`, accountID)
		if err != nil {
			return err
		}
		for prows.Next() {
			var id string
			var st modelState
			if err := prows.Scan(&id, &st.pin, &st.chat, &st.anthropic, &st.responses, &st.testedAt, &st.source, &st.note, &st.vocab, &st.required); err != nil {
				prows.Close()
				return err
			}
			prior[id] = st
		}
		prows.Close()
		if err := prows.Err(); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM models WHERE account_id=?`, accountID); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `
INSERT INTO models (account_id, model_id, display_name, owned_by) VALUES (?,?,?,?)
ON CONFLICT(account_id, model_id) DO UPDATE SET
  display_name=excluded.display_name, owned_by=excluded.owned_by`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, m := range models {
			if m.ID == "" {
				continue
			}
			if _, err := stmt.ExecContext(ctx, accountID, m.ID, m.Display, m.OwnedBy); err != nil {
				return err
			}
			st, ok := prior[m.ID]
			if !ok {
				continue // a brand-new model: nothing to carry over
			}
			if _, err := tx.ExecContext(ctx, `
UPDATE models SET proto_pin=?, proto_chat=?, proto_anthropic=?, proto_responses=?, proto_tested_at=?,
       proto_source=?, proto_note=?, reasoning_vocab=?, reasoning_required=?
WHERE account_id=? AND model_id=?`,
				st.pin, st.chat, st.anthropic, st.responses, st.testedAt, st.source, st.note, st.vocab, st.required, accountID, m.ID); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE accounts SET catalog_synced_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE id=?`, accountID); err != nil {
			return err
		}
		return d.syncAutoFree(ctx, tx, 0)
	})
}

// ModelPin returns the pinned surface for one model ("" when unpinned or the
// model row does not exist). A pin is enforced by the router, never rerouted.
func (d *DB) ModelPin(ctx context.Context, accountID int64, modelID string) (string, error) {
	var pin sql.NullString
	err := d.r.QueryRowContext(ctx,
		`SELECT proto_pin FROM models WHERE account_id=? AND model_id=?`, accountID, modelID).Scan(&pin)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return pin.String, nil
}

// SetModelPin stores a pin (empty clears it). The caller validates the value.
func (d *DB) SetModelPin(ctx context.Context, accountID int64, modelID, pin string) error {
	return d.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var v any
		if pin != "" {
			v = pin
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE models SET proto_pin=? WHERE account_id=? AND model_id=?`, v, accountID, modelID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// ModelFacts is one model row's routing facts: its pin and its probed
// capability per wire, with the same meanings ModelPin and
// ModelSupportsSurface give them (a nil capability is UNTESTED).
type ModelFacts struct {
	Pin       string
	Chat      *bool
	Anthropic *bool
	Responses *bool
	// Reasoning is what the model accepts for `reasoning_effort`, learned from
	// its own refusal. The zero value is "nothing known", and every caller must
	// treat that as "send the client's request untouched".
	Reasoning provider.ReasoningRule
}

// Supports returns the probed capability for one wire (nil = untested).
func (f ModelFacts) Supports(s provider.Surface) *bool {
	switch s {
	case provider.SurfaceChat:
		return f.Chat
	case provider.SurfaceAnthropic:
		return f.Anthropic
	case provider.SurfaceResponses:
		return f.Responses
	}
	// A service surface (embeddings, images, audio, ...) has no probe column:
	// the chat verdict says nothing about it, so it is unknown, never false.
	return nil
}

// protoColumn names the probe-verdict column of a CHAT wire. ok=false for a
// service surface: no probe covers it, and reading or writing the chat column
// in its place would make every embedding/image model "unsupported" on the
// endpoint it actually serves.
func protoColumn(s provider.Surface) (string, bool) {
	switch s {
	case provider.SurfaceChat:
		return "proto_chat", true
	case provider.SurfaceAnthropic:
		return "proto_anthropic", true
	case provider.SurfaceResponses:
		return "proto_responses", true
	}
	return "", false
}

// ModelFacts reads the pin and every capability column in one query, so wire
// selection costs one row read per hop instead of one per question. A model
// absent from the catalog has no pin and untested capabilities, exactly as
// ModelPin and ModelSupportsSurface report it.
func (d *DB) ModelFacts(ctx context.Context, accountID int64, modelID string) (ModelFacts, error) {
	var (
		pin       sql.NullString
		oa, an, r sql.NullInt64
		vocab     sql.NullString
		required  sql.NullInt64
	)
	err := d.r.QueryRowContext(ctx, `
SELECT proto_pin, proto_chat, proto_anthropic, proto_responses, reasoning_vocab, reasoning_required
FROM models WHERE account_id=? AND model_id=?`, accountID, modelID).Scan(&pin, &oa, &an, &r, &vocab, &required)
	if errors.Is(err, sql.ErrNoRows) {
		return ModelFacts{}, nil
	}
	if err != nil {
		return ModelFacts{}, err
	}
	return ModelFacts{
		Pin: pin.String, Chat: nullBoolPtr(oa), Anthropic: nullBoolPtr(an), Responses: nullBoolPtr(r),
		Reasoning: reasoningRuleFrom(vocab, required),
	}, nil
}

// reasoningRuleFrom rebuilds the stored rule. Keeping it here (and not at the
// call sites) means the "unknown" representation lives in exactly one place.
func reasoningRuleFrom(vocab sql.NullString, required sql.NullInt64) provider.ReasoningRule {
	r := provider.ReasoningRule{}
	if vocab.Valid && vocab.String != "" {
		for _, p := range strings.Split(vocab.String, ",") {
			if v := strings.TrimSpace(p); v != "" {
				r.Allowed = append(r.Allowed, v)
			}
		}
	}
	// NULL means nobody has observed the model's behaviour; only a stored 1 or
	// 0 is a fact.
	if required.Valid {
		r.Required = required.Int64 == 1
		r.Known = true
	}
	if len(r.Allowed) > 0 {
		r.Known = true
	}
	return r
}

// LearnModelReasoning records what a model accepts for `reasoning_effort`,
// learned from its own refusal. It only ever writes a rule that carries
// information — an empty struct is a no-op, so a mis-parse can never erase a
// vocabulary that is already known.
//
// The two columns MERGE rather than replace: refusals arrive one fact at a
// time ("cannot be disabled" names no list; "Supported values" names no
// mandate), so a rule that says nothing about a column keeps what is stored,
// and a learned mandate is never lowered back to "not required".
func (d *DB) LearnModelReasoning(ctx context.Context, accountID int64, modelID string, r provider.ReasoningRule) (bool, error) {
	if accountID == 0 || modelID == "" || !r.Known {
		return false, nil
	}
	vocab := strings.Join(r.Allowed, ",")
	var required any // NULL when the provider said nothing about it
	if r.Required {
		required = 1
	} else if len(r.Allowed) > 0 {
		// A named vocabulary without a mandate is a fact too: reasoning is not
		// required, so record 0 rather than leaving the question open.
		required = 0
	}
	// kept reports whether the rule landed on a catalog row. The caller needs
	// it: a model that is not in the catalog (a combo hop, or one a refresh
	// retired) silently absorbs the rule, and an operator wondering why a
	// vocabulary "did not stick" has nothing else to go on.
	var kept bool
	err := d.WithWriteTx(ctx, func(tx *sql.Tx) error {
		// UPDATE only, never INSERT: a row here is a catalog entry — it lists in
		// /v1/models and passes the router's ModelExists check — so learning
		// for a model the catalog does not hold (a combo hop, or one a refresh
		// retired mid-request) would make it routable. Direct routes cannot
		// reach an uncatalogued model anyway, and a refresh would drop the
		// phantom row's vocabulary with it.
		res, err := tx.ExecContext(ctx, `
UPDATE models SET
  reasoning_vocab=COALESCE(?1, reasoning_vocab),
  reasoning_required=CASE
    WHEN ?2 IS NULL OR reasoning_required = 1 THEN reasoning_required
    ELSE ?2 END
WHERE account_id=?3 AND model_id=?4`,
			nullIfEmpty(vocab), required, accountID, modelID)
		if err != nil {
			return err
		}
		if n, aerr := res.RowsAffected(); aerr == nil {
			kept = n > 0
		}
		return nil
	})
	return kept, err
}

// ModelSupportsSurface returns the recorded protocol capability for one
// (account, model, surface). A non-nil false means probed INCOMPATIBLE, a
// non-nil true means probed compatible, and NIL means UNTESTED — a state every
// caller must read as "allowed": the upstream stays authoritative, and
// recording nothing beats dropping a hop that actually works.
func (d *DB) ModelSupportsSurface(ctx context.Context, accountID int64, modelID string, s provider.Surface) (*bool, error) {
	col, ok := protoColumn(s)
	if !ok {
		return nil, nil
	}
	var v sql.NullInt64
	err := d.r.QueryRowContext(ctx,
		`SELECT `+col+` FROM models WHERE account_id=? AND model_id=?`, accountID, modelID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		// Not in the catalog — a model discovered by the sweep before a sync,
		// or one removed since. Unknown, never "unsupported".
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !v.Valid {
		return nil, nil
	}
	supported := v.Int64 != 0
	return &supported, nil
}

// ModelExists reports whether an account's catalog contains a model.
// An empty catalog (never synced) returns true so a fresh account still routes
// — the upstream is authoritative and will reject an unknown model itself.
func (d *DB) ModelExists(ctx context.Context, accountID int64, modelID string) (bool, error) {
	// One indexed query on the hot path (it runs per hop per request): the
	// model row exists, or the account has no catalog rows at all.
	var ok bool
	err := d.r.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM models WHERE account_id=? AND model_id=?)
    OR NOT EXISTS(SELECT 1 FROM models WHERE account_id=?)`,
		accountID, modelID, accountID).Scan(&ok)
	if err != nil {
		return false, err
	}
	return ok, nil
}

// AllNamespaces lists every "<namespace>/<model>" pair, for helpful 404s and
// for /v1/models. Accounts with an unsynced catalog appear bare.
func (d *DB) AllNamespaces(ctx context.Context) ([]string, error) {
	rows, err := d.r.QueryContext(ctx, `
SELECT a.namespace, m.model_id
FROM accounts a
LEFT JOIN models m ON m.account_id = a.id
WHERE a.enabled = 1
ORDER BY a.namespace, m.model_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var ns string
		var model sql.NullString
		if err := rows.Scan(&ns, &model); err != nil {
			return nil, err
		}
		if model.Valid && model.String != "" {
			out = append(out, ns+"/"+model.String)
		} else {
			out = append(out, ns+"/…")
		}
	}
	return out, rows.Err()
}

// ModelEntry is one /v1/models row.
type ModelEntry struct {
	ID       string `json:"id"`
	OwnedBy  string `json:"owned_by"`
	Created  int64  `json:"created"`
	Object   string `json:"object"`
	Protocol struct {
		Chat      *bool `json:"chat,omitempty"`
		Anthropic *bool `json:"anthropic,omitempty"`
		Responses *bool `json:"responses,omitempty"`
	} `json:"protocol,omitempty"`
}

// ListModelEntries returns the catalog as "<namespace>/<model>" ids for /v1/models.
func (d *DB) ListModelEntries(ctx context.Context) ([]ModelEntry, error) {
	rows, err := d.r.QueryContext(ctx, `
SELECT a.namespace, m.model_id, COALESCE(m.owned_by,''), COALESCE(m.display_name,''),
       m.proto_chat, m.proto_anthropic, m.proto_responses
FROM accounts a
JOIN models m ON m.account_id = a.id
WHERE a.enabled = 1
ORDER BY a.namespace, m.model_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ModelEntry{}
	for rows.Next() {
		var ns, model, owned, display string
		var po, pa, pr sql.NullInt64
		if err := rows.Scan(&ns, &model, &owned, &display, &po, &pa, &pr); err != nil {
			return nil, err
		}
		e := ModelEntry{ID: ns + "/" + model, OwnedBy: ns, Object: "model"}
		if owned != "" {
			e.OwnedBy = owned
		}
		e.Protocol.Chat = nullBoolPtr(po)
		e.Protocol.Anthropic = nullBoolPtr(pa)
		e.Protocol.Responses = nullBoolPtr(pr)
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullBoolPtr(n sql.NullInt64) *bool {
	if !n.Valid {
		return nil
	}
	b := n.Int64 == 1
	return &b
}

// ── client tokens ───────────────────────────────────────────────────────────

// ClientByToken resolves a bearer token to its client name + roles.
// Tokens are stored hashed; the plaintext is never persisted.
func (d *DB) ClientByToken(ctx context.Context, token string) (name string, roles []string, err error) {
	if token == "" {
		return "", nil, ErrNotFound
	}
	h := HashToken(token)
	var rolesCSV, expiresAt string
	var enabled int
	err = d.r.QueryRowContext(ctx,
		`SELECT name, roles, enabled, COALESCE(expires_at,'') FROM client_tokens WHERE token_hash = ?`, h).
		Scan(&name, &rolesCSV, &enabled, &expiresAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil, ErrNotFound
		}
		return "", nil, err
	}
	if enabled != 1 {
		return "", nil, ErrNotFound
	}
	if expiresAt != "" {
		t, perr := time.Parse(time.RFC3339, expiresAt)
		if perr != nil || !time.Now().Before(t) {
			return "", nil, ErrTokenExpired
		}
	}
	return name, strings.Split(rolesCSV, ","), nil
}

// AddClientToken stores a new client token (hashed). Returns the id.
func (d *DB) AddClientToken(ctx context.Context, name, plaintextToken, roles string) (int64, error) {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(plaintextToken) == "" {
		return 0, errors.New("store: name and token are required")
	}
	if roles == "" {
		roles = "infer"
	}
	var id int64
	err := d.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`INSERT INTO client_tokens (name, token_hash, roles, enabled) VALUES (?,?,?,1)`,
			name, HashToken(plaintextToken), roles)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// HasKeyByHint reports whether an account already stores a key with this hint.
// Used by seeding so a restart never duplicates rows (we compare hints because
// the plaintext is not available after encryption).
func (d *DB) HasKeyByHint(ctx context.Context, accountID int64, hint string) (bool, error) {
	var n int
	err := d.r.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM provider_keys WHERE account_id=? AND key_hint=?`, accountID, hint).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// UpsertClientToken inserts or replaces a client token (hashed). Idempotent by
// name, so re-seeding on boot never duplicates.
func (d *DB) UpsertClientToken(ctx context.Context, name, plaintextToken, roles string) error {
	if strings.TrimSpace(name) == "" || strings.TrimSpace(plaintextToken) == "" {
		return errors.New("store: name and token are required")
	}
	if roles == "" {
		roles = "infer"
	}
	hash := HashToken(plaintextToken)
	return d.WithWriteTx(ctx, func(tx *sql.Tx) error {
		// token_hash is UNIQUE alongside name, so ON CONFLICT(name) alone is not
		// enough: when the incoming plaintext already belongs to a DIFFERENT row
		// (token not rotated, or two config names seeded the same value) the hash
		// index rejects the write BEFORE ON CONFLICT(name) can apply, and boot
		// died with "UNIQUE constraint failed: client_tokens.token_hash".
		//
		// Step 1 releases the hash. It is only ever held by a row whose OWN name
		// is not `name` — that row's token is being reassigned to `name`, so it
		// is unreachable by definition and safe to delete. Nothing else is
		// touched: an unrelated row's token keeps its name and its row.
		// (Doing this as a DELETE rather than a rename avoids inventing a
		// placeholder name that could itself collide, and a UNIQUE index has no
		// deferred mode to lean on.)
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM client_tokens WHERE token_hash = ? AND name <> ?`,
			hash, name); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
INSERT INTO client_tokens (name, token_hash, roles, enabled) VALUES (?,?,?,1)
ON CONFLICT(name) DO UPDATE SET
  token_hash=excluded.token_hash, roles=excluded.roles, enabled=1`,
			name, hash, roles)
		return err
	})
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// orDefault returns v, or def when v is empty.
func orDefault(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

// openManagementKey decrypts a stored management key. A value that is still
// encrypted after this (wrong key, damaged value, or no cipher loaded) is
// dropped: sending the ciphertext upstream as a credential would leak it and
// could never work.
func (d *DB) openManagementKey(stored string) string {
	if !strings.HasPrefix(stored, cryptoPrefix) {
		return stored
	}
	if d.crypto != nil {
		if dec, err := d.crypto.Decrypt(stored); err == nil {
			return dec
		}
	}
	return ""
}
