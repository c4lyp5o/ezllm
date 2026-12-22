package main

import (
	"bufio"
	"context"
	"database/sql"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/c4lyp5o/ezllm/internal/store"
)

// TestBootChild is not a test: bootOnce re-runs this binary into it, and it
// becomes a real ezllm.
func TestBootChild(t *testing.T) {
	cfg := os.Getenv("EZLLM_TEST_BOOT_CONFIG")
	if cfg == "" {
		t.Skip("only as bootOnce's child")
	}
	os.Args = []string{"ezllm", "-config", cfg}
	main()
	os.Exit(0)
}

// bootOnce starts a real ezllm on dir and returns its log up to "listening",
// or to its exit when it refuses to start.
func bootOnce(t *testing.T, dir, yaml string, env ...string) string {
	t.Helper()
	return bootWith(t, dir, yaml, func(string) {}, env...)
}

// bootWith is bootOnce that calls probe with the running ezllm's URL.
func bootWith(t *testing.T, dir, yaml string, probe func(url string), env ...string) string {
	t.Helper()
	addr := freeAddr(t)
	cfg := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfg, []byte("listen: 127.0.0.1:1\n"+yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestBootChild$")
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "SYSTEMROOT=" + os.Getenv("SYSTEMROOT"),
		"EZLLM_TEST_BOOT_CONFIG=" + cfg, "EZLLM_DATA_DIR=" + dir, "EZLLM_ADDR=" + addr,
		"EZLLM_DASHBOARD_PASSWORD=throwaway-password", "EZLLM_PRICE_REFRESH=off", "EZLLM_UPDATE_CHECK=off",
	}, env...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	for sc := bufio.NewScanner(out); sc.Scan(); {
		log.WriteString(sc.Text() + "\n")
		if strings.Contains(sc.Text(), " listening addr=") {
			probe("http://" + addr)
			break
		}
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	if ctx.Err() != nil {
		t.Fatalf("the start hung:\n%s", log.String())
	}
	return log.String()
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// rawDB edits a stopped ezllm's database.
func rawDB(t *testing.T, dir string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ezllm.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// A fixed offset is a timezone Settings accepts, so the next start must too.
func TestBootAcceptsAFixedOffsetTimezone(t *testing.T) {
	dir := t.TempDir()
	if log := bootOnce(t, dir, "", "EZLLM_USAGE_TZ=+08:00"); !strings.Contains(log, " listening ") {
		t.Fatalf("EZLLM_USAGE_TZ=+08:00 stopped the start:\n%s", log)
	}
	rawDB(t, dir, `INSERT OR REPLACE INTO instance_settings(id,revision,values_json) VALUES(1,1,'{"usage_timezone":"+08:00"}')`)
	if log := bootOnce(t, dir, ""); !strings.Contains(log, " listening ") {
		t.Fatalf("a saved +08:00 stopped the start:\n%s", log)
	}
	if log := bootOnce(t, dir, "", "EZLLM_USAGE_TZ=Mars/Base"); strings.Contains(log, " listening ") || !strings.Contains(log, "Mars/Base") {
		t.Fatalf("a zone that does not exist must stop the start by name:\n%s", log)
	}
}

// A config.yaml provider that hangs neither delays nor fails the start, and a
// restart keeps what the dashboard changed.
func TestBootLeavesProvidersToTheDashboard(t *testing.T) {
	hung, err := net.Listen("tcp", "127.0.0.1:0") // accepts, never answers
	if err != nil {
		t.Fatal(err)
	}
	defer hung.Close()
	dir := t.TempDir()
	base := "http://" + hung.Addr().String() + "/v1"
	yaml := "providers:\n  one: {kind: openai-compatible, base_url: \"" + base + "\"}\n  two: {kind: openai-compatible, base_url: \"" + base + "\"}\n"
	bootOnce(t, dir, yaml)
	rawDB(t, dir,
		`INSERT INTO provider_keys(account_id,label,key_hint,key_plain) SELECT id,'main','hint','sk-throwaway' FROM accounts`,
		`UPDATE accounts SET enabled=0, base_url='https://edited.example.com/v1' WHERE namespace='one'`)
	if log := bootOnce(t, dir, yaml); !strings.Contains(log, " listening ") {
		t.Fatalf("no start:\n%s", log)
	}
	db, err := store.Open(context.Background(), store.Options{Path: filepath.Join(dir, "ezllm.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	accounts, err := db.ListAccounts(context.Background())
	if err != nil || len(accounts) != 2 {
		t.Fatalf("accounts = %d, %v; want the two from config.yaml", len(accounts), err)
	}
	for _, a := range accounts {
		if a.Namespace == "one" && (a.Enabled || a.BaseURL != "https://edited.example.com/v1") {
			t.Fatalf("the restart undid the dashboard's edits: enabled=%v base_url=%s", a.Enabled, a.BaseURL)
		}
	}
}

// Without its key file, a database that holds encrypted secrets says so and
// gets no new key; one without any still starts.
func TestBootRefusesALostMasterKey(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "ezllm-master.key")
	bootOnce(t, dir, "")
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if log := bootOnce(t, dir, ""); !strings.Contains(log, " listening ") {
		t.Fatalf("nothing is encrypted, so a new key is fine:\n%s", log)
	}
	rawDB(t, dir,
		`INSERT INTO accounts(name,namespace,kind,base_url) VALUES('a','a','openai-compatible','https://a.example.com/v1')`,
		`INSERT INTO provider_keys(account_id,label,key_hint,key_plain) SELECT id,'main','hint','sk-throwaway' FROM accounts`)
	bootOnce(t, dir, "") // encrypts it
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	log := bootOnce(t, dir, "")
	if strings.Contains(log, " listening ") || !strings.Contains(log, key+" is missing") {
		t.Fatalf("want a refusal that names the missing key file:\n%s", log)
	}
	if _, err := os.Stat(key); !os.IsNotExist(err) {
		t.Fatal("a new key file was made")
	}
}

// EZLLM_CORS_ORIGINS reaches the server: the dashboard has long said to set it,
// and nothing read it.
func TestBootReadsCORSOrigins(t *testing.T) {
	if log := bootOnce(t, t.TempDir(), "", "EZLLM_CORS_ORIGINS=app.example.com"); strings.Contains(log, " listening ") || !strings.Contains(log, "EZLLM_CORS_ORIGINS") {
		t.Fatalf("a value that is not an origin must stop the start:\n%s", log)
	}
	bootWith(t, t.TempDir(), "", func(url string) {
		for origin, want := range map[string]string{"https://app.example.com": "https://app.example.com", "https://other.example.com": ""} {
			req, _ := http.NewRequest("OPTIONS", url+"/v1/models", nil)
			req.Header.Set("Origin", origin)
			var resp *http.Response
			var err error
			for range 50 { // the line is logged just before the port opens
				if resp, err = http.DefaultClient.Do(req); err == nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err != nil {
				t.Error(err)
				return
			}
			resp.Body.Close()
			if got := resp.Header.Get("Access-Control-Allow-Origin"); got != want {
				t.Errorf("%s got Access-Control-Allow-Origin %q, want %q", origin, got, want)
			}
		}
	}, "EZLLM_CORS_ORIGINS=https://app.example.com")
}
