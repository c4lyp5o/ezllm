package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// Enabling a master key used to encrypt only provider_keys at boot. The
// management key (accounts.management_key_plain) and notification channel
// secrets encrypted only on WRITE, so secrets stored while no master key
// was configured stayed plaintext indefinitely — an operator enabling
// encryption reasonably believes everything at rest is sealed. The boot
// migration now covers all three columns.
func TestBootMigrationEncryptsManagementKeyAndChannelSecrets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "m.sqlite")
	ctx := context.Background()

	// Phase 1: no master key — plaintext at rest, as a pre-encryption
	// deployment (or one configured before the key existed) would hold.
	db, err := Open(ctx, Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	aid, err := db.CreateAccount(ctx, AccountInput{
		Name: "TokenRouter", Namespace: "tokenrouter", Kind: "openai-compatible",
		BaseURL: "https://api.tokenrouter.com/v1", ManagementKey: "mgmt-plain-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.AddKey(ctx, aid, "primary", "sk-plain-provider-key"); err != nil {
		t.Fatal(err)
	}
	chID, err := db.CreateNotificationChannel(ctx, NotificationChannel{Kind: "discord", Name: "ops", Enabled: true, MinSeverity: "warn"},
		map[string]string{"webhook_url": "https://discord.com/api/webhooks/123/very-secret-token"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// Phase 2: reopen with a master key — boot migration must seal all three.
	db2, err := Open(ctx, Options{Path: path, MasterSecret: "migration-test-master"})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()

	var mgmtRaw, secretsRaw, providerRaw string
	if err := db2.r.QueryRowContext(ctx, `SELECT management_key_plain FROM accounts WHERE id=?`, aid).Scan(&mgmtRaw); err != nil {
		t.Fatal(err)
	}
	if err := db2.r.QueryRowContext(ctx, `SELECT secrets FROM notification_channels WHERE id=?`, chID).Scan(&secretsRaw); err != nil {
		t.Fatal(err)
	}
	if err := db2.r.QueryRowContext(ctx, `SELECT key_plain FROM provider_keys WHERE account_id=?`, aid).Scan(&providerRaw); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{"management_key_plain": mgmtRaw, "channel secrets": secretsRaw, "provider_keys": providerRaw} {
		if !strings.HasPrefix(raw, cryptoPrefix) {
			t.Errorf("%s at rest = %q, want enc:v1 ciphertext after enabling the master key", name, raw)
		}
	}
	if strings.Contains(mgmtRaw, "mgmt-plain") || strings.Contains(secretsRaw, "very-secret") || strings.Contains(providerRaw, "sk-plain") {
		t.Error("a plaintext secret survived the boot migration")
	}

	// Round-trip: the public readers still hand back the original values.
	acct, err := db2.GetAccount(ctx, aid)
	if err != nil {
		t.Fatal(err)
	}
	if !acct.ManagementKeySet {
		t.Error("management key no longer reads as set after migration")
	}
	ch, err := db2.NotificationChannel(ctx, chID)
	if err != nil {
		t.Fatal(err)
	}
	if got := ch.Secrets()["webhook_url"]; got != "https://discord.com/api/webhooks/123/very-secret-token" {
		t.Errorf("channel secret after migration = %q", got)
	}

	// Idempotent: a second boot with the same key leaves rows valid.
	if err := db2.Close(); err != nil {
		t.Fatal(err)
	}
	db3, err := Open(ctx, Options{Path: path, MasterSecret: "migration-test-master"})
	if err != nil {
		t.Fatalf("reopen with same master key: %v", err)
	}
	defer db3.Close()
	if _, err := db3.NotificationChannel(ctx, chID); err != nil {
		t.Errorf("channel unreadable after second boot: %v", err)
	}
}
