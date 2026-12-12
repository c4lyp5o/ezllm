package backup

import (
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/c4lyp5o/ezllm/internal/provider"
	"github.com/c4lyp5o/ezllm/internal/store"
)

const testMaster = "active-environment-master-key-for-tests"
const testSecret = "independent-backup-encryption-secret-for-tests"

func backupDB(t *testing.T) *store.DB {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "live.sqlite"), MasterSecret: testMaster})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	id, err := db.UpsertAccount(ctx, provider.Account{Name: "test", Namespace: "test", Kind: provider.KindOpenAICompatible, BaseURL: "https://example.invalid/v1", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = db.AddKey(ctx, id, "test", "provider-secret-test-value"); err != nil {
		t.Fatal(err)
	}
	if err = db.CompleteDashboardSetup(ctx, "test-dashboard-password"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.DashboardLogin(ctx, "test-dashboard-password"); err != nil {
		t.Fatal(err)
	}
	return db
}
func TestSettingsBackupWALVerifyRestoreAndRetention(t *testing.T) {
	db := backupDB(t)
	ctx := context.Background()
	dir := t.TempDir()
	m := New(db, dir, testSecret, testMaster)
	db.RecordCall(store.Call{Client: "test", Model: "m", TokensIn: 7})
	// Keep committing unrelated WAL rows while the online snapshot runs.
	writerCtx, stopWriter := context.WithCancel(ctx)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-writerCtx.Done():
				return
			case <-ticker.C:
				db.RecordCall(store.Call{Client: "concurrent", Model: "m", TokensIn: 1})
			}
		}
	}()
	defer func() { stopWriter(); <-writerDone }()

	for i := 0; i < 2; i++ {
		if err := m.Reserve(); err != nil {
			t.Fatal(err)
		}
		if err := m.Reserve(); err == nil {
			t.Fatal("overlapping backup accepted")
		}
		if err := m.RunReserved(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	status := m.Status()
	if status.Running || status.LastOutcome != "success" || len(status.Backups) != 1 {
		t.Fatal(status)
	}
	restarted := New(db, dir, testSecret, testMaster)
	if restarted.Status().LastOutcome != "success" {
		t.Fatal("backup status did not survive manager restart")
	}
	archive := filepath.Join(dir, status.Backups[0].ID+".tar.gz.age")
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), testMaster) || strings.Contains(string(raw), "SQLite format") {
		t.Fatal("plaintext backup exposed")
	}
	if _, err = Verify(ctx, archive, testSecret); err != nil {
		t.Fatal(err)
	}
	if _, err = Verify(ctx, archive, "incorrect-backup-secret"); err == nil {
		t.Fatal("wrong secret accepted")
	}
	broken := filepath.Join(dir, "truncated.age")
	if err = os.WriteFile(broken, raw[:len(raw)-20], 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = Verify(ctx, broken, testSecret); err == nil {
		t.Fatal("truncated archive accepted")
	}
	output := filepath.Join(t.TempDir(), "restored")
	if err = Restore(ctx, archive, testSecret, output); err != nil {
		t.Fatal(err)
	}
	if err = Restore(ctx, archive, testSecret, output); err == nil {
		t.Fatal("existing destination overwritten")
	}
	restored, err := store.Open(ctx, store.Options{Path: filepath.Join(output, "ezllm.sqlite"), MasterSecret: testMaster})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	rows, err := restored.ListDashboardSessions(ctx, "")
	if err != nil || len(rows) != 0 {
		t.Fatal("restored sessions not revoked", rows, err)
	}
	var calls int
	if err = restored.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM calls WHERE client='test' AND tokens_in=7`).Scan(&calls); err != nil || calls != 1 {
		t.Fatal("WAL ledger missing", calls, err)
	}
	// A failed or cancelled job cannot prune the successful backup.
	if err = m.Reserve(); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err = m.RunReserved(cancelled, 1); err == nil {
		t.Fatal("cancelled job succeeded")
	}
	if len(m.Status().Backups) != 1 {
		t.Fatal("failure pruned backup")
	}
}

// A crafted archive whose ezllm.sqlite tar header declares more than the
// restore cap must be refused at the header — before any member bytes are
// copied to disk — not discovered after filling it.
func TestRestoreRefusesOversizedDatabaseMember(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "crafted.tar.gz.age")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	w, err := age.Encrypt(f, testSecretRecipient(t))
	if err != nil {
		t.Fatal(err)
	}
	gw := gzip.NewWriter(w)
	// Hand-built tar header with a Size field just past the cap; body is
	// deliberately short — extract must refuse on the header alone, before
	// copying anything. (tar.Writer would refuse to close with unwritten
	// declared bytes.)
	var block [512]byte
	copy(block[0:], "ezllm.sqlite")
	copy(block[100:], "0000600\x00")              // mode
	copy(block[108:], "0000000\x00")              // uid
	copy(block[116:], "0000000\x00")              // gid
	copy(block[124:], octal(maxRestoreDBBytes+1)) // size
	copy(block[136:], "00000000000\x00")          // mtime
	copy(block[156:], "0")                        // typeflag: regular file
	copy(block[257:], "ustar\x0000")              // magic+version
	// checksum over the header with the field blanked
	for i := 148; i < 156; i++ {
		block[i] = ' '
	}
	sum := 0
	for _, c := range block {
		sum += int(c)
	}
	copy(block[148:], octal6(sum))
	if _, err := gw.Write(block[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.Write([]byte("tiny")); err != nil {
		t.Fatal(err)
	}
	if _, err := gw.Write(make([]byte, 1024)); err != nil { // end blocks
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "restored")
	err = Restore(context.Background(), archive, testSecret, dest)
	if err == nil || !strings.Contains(err.Error(), "size cap") {
		t.Fatalf("Restore err = %v, want the size-cap refusal", err)
	}
	// Nothing was left behind at the destination.
	if _, serr := os.Lstat(dest); !os.IsNotExist(serr) {
		t.Fatalf("destination exists after refused restore: %v", serr)
	}
}

// octal formats n as a tar numeric field (zero-padded octal + NUL).
func octal(n int64) string { return fmt.Sprintf("%011o\x00", n) }

func octal6(n int) string { return fmt.Sprintf("%06o\x00 ", n) }

func testSecretRecipient(t *testing.T) age.Recipient {
	t.Helper()
	r, err := age.NewScryptRecipient(testSecret)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSettingsBackupWrongMasterAndUnavailableStorage(t *testing.T) {
	db := backupDB(t)
	ctx := context.Background()
	m := New(db, t.TempDir(), testSecret, "wrong-master-key")
	if err := m.Reserve(); err != nil {
		t.Fatal(err)
	}
	if err := m.RunReserved(ctx, 7); err == nil {
		t.Fatal("wrong master key verified")
	}
	if len(m.Status().Backups) != 0 {
		t.Fatal("invalid backup published")
	}
	if err := New(db, t.TempDir(), testMaster, testMaster).Check(); err == nil {
		t.Fatal("reused master secret accepted")
	}
	file := filepath.Join(t.TempDir(), "file")
	_ = os.WriteFile(file, []byte("occupied"), 0600)
	if err := New(db, file, testSecret, testMaster).Check(); err == nil {
		t.Fatal("file accepted as destination")
	}
}

// A notification channel's secret is a credential: a backup whose key cannot
// decrypt it must not verify, even with no provider key to trip on.
func TestSettingsBackupVerifiesNotificationChannelSecrets(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "live.sqlite"), MasterSecret: testMaster})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.CreateNotificationChannel(ctx, store.NotificationChannel{Kind: "discord", Name: "ops", Enabled: true, MinSeverity: "warn"},
		map[string]string{"webhook_url": "https://discord.com/api/webhooks/1/secret-part"}); err != nil {
		t.Fatal(err)
	}
	if err = db.CompleteDashboardSetup(ctx, "test-dashboard-password"); err != nil {
		t.Fatal(err)
	}
	bad := New(db, t.TempDir(), testSecret, "wrong-master-key")
	if err := bad.Reserve(); err != nil {
		t.Fatal(err)
	}
	if err := bad.RunReserved(ctx, 7); err == nil {
		t.Fatal("a backup that cannot decrypt the channel secret verified")
	}
	good := New(db, t.TempDir(), testSecret, testMaster)
	if err := good.Reserve(); err != nil {
		t.Fatal(err)
	}
	if err := good.RunReserved(ctx, 7); err != nil {
		t.Fatalf("a good backup failed: %v", err)
	}
}
