package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const asset = "nanoagent-test"

// fakeGitHub serves releases whose binary is the tag name itself.
func fakeGitHub(t *testing.T, badSum map[string]bool) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer ghp_aaaaaaaaaaaaaaaaaaaaaaaa" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		p := r.URL.Path
		tag := ""
		switch {
		case p == "/repos/me/bot/releases/latest":
			tag = "v1.1.0"
		case strings.HasPrefix(p, "/repos/me/bot/releases/tags/"):
			tag = strings.TrimPrefix(p, "/repos/me/bot/releases/tags/")
		case strings.HasPrefix(p, "/dl/"):
			name := strings.TrimPrefix(p, "/dl/")
			tag, file, _ := strings.Cut(name, "/")
			bin := []byte("binary " + tag)
			if file == asset {
				_, _ = w.Write(bin)
				return
			}
			sum := sha256.Sum256(bin)
			if badSum[tag] {
				sum = sha256.Sum256([]byte("other"))
			}
			fmt.Fprintf(w, "%s  %s\n", hex.EncodeToString(sum[:]), asset)
			return
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": tag, "name": tag, "body": "notes for " + tag, "published_at": "2026-12-01T10:00:00Z",
			"assets": []map[string]any{
				{"name": asset, "url": srv.URL + "/dl/" + tag + "/" + asset, "size": 20},
				{"name": SumsAsset, "url": srv.URL + "/dl/" + tag + "/" + SumsAsset, "size": 80},
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newLayout creates a state directory running version v1.0.0.
func newLayout(t *testing.T, srv *httptest.Server) *Updater {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows; covered on Linux")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, releaseDir, "v1.0.0"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, releaseDir, "v1.0.0", binName), []byte("binary v1.0.0"), 0o755); err != nil {
		t.Fatal(err)
	}
	u := &Updater{Root: root, Version: "v1.0.0", Validate: func(context.Context, string) error { return nil }}
	if err := u.switchTo("v1.0.0"); err != nil {
		t.Fatal(err)
	}
	if srv != nil {
		u.GitHub = &GitHub{API: srv.URL, Asset: asset, HTTP: srv.Client(),
			Repo: func() (string, string) { return "me/bot", "ghp_aaaaaaaaaaaaaaaaaaaaaaaa" }}
	}
	return u
}

func TestInstallConfirmAndRollback(t *testing.T) {
	u := newLayout(t, fakeGitHub(t, nil))
	ctx := context.Background()

	reply, approval, _ := u.Command(ctx, "/update")
	if approval != "upd:v1.1.0" || !strings.Contains(reply, "v1.0.0 → v1.1.0") || !strings.Contains(reply, "notes for v1.1.0") {
		t.Fatalf("%q %q", reply, approval)
	}
	text, restart, _ := u.Apply(ctx, approval, "42")
	if !restart || !strings.Contains(text, "v1.1.0") {
		t.Fatal(text)
	}
	if u.Current() != "v1.1.0" {
		t.Fatal(u.Current())
	}
	b, _ := os.ReadFile(filepath.Join(u.Root, "current", binName))
	if string(b) != "binary v1.1.0" {
		t.Fatalf("%q", b)
	}
	if s := u.ReadState(); s.Previous != "v1.0.0" || s.Pending != "v1.1.0" || s.Chat != "42" {
		t.Fatalf("%+v", s)
	}
	if v, chat := u.Confirm(); v != "v1.1.0" || chat != "42" {
		t.Fatal(v, chat)
	}
	if v, _ := u.Confirm(); v != "" {
		t.Fatal("confirmed twice")
	}
	if _, _, _ = u.Command(ctx, "/update"); u.Current() != "v1.1.0" {
		t.Fatal("changed without approval")
	}
	if reply, approval, _ := u.Command(ctx, "/update"); approval != "" || !strings.Contains(reply, "Ya estás") {
		t.Fatal(reply)
	}

	reply, approval, _ = u.Command(ctx, "/rollback")
	if approval != "rb:v1.0.0" || !strings.Contains(reply, "v1.1.0 a v1.0.0") {
		t.Fatal(reply, approval)
	}
	if text, restart, _ := u.Apply(ctx, approval, "42"); !restart || u.Current() != "v1.0.0" {
		t.Fatal(text)
	}
	// The old button now names a version that is no longer the previous one.
	if text, restart, _ := u.Apply(ctx, "rb:v1.0.0", "42"); restart || !strings.Contains(text, "antiguo") {
		t.Fatal(text)
	}
}

func TestBadDownloadsChangeNothing(t *testing.T) {
	u := newLayout(t, fakeGitHub(t, map[string]bool{"v1.1.0": true}))
	ctx := context.Background()
	if _, err := u.Install(ctx, "v1.1.0", ""); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatal(err)
	}
	u.Validate = func(context.Context, string) error { return errors.New("config rejected") }
	if _, err := u.Install(ctx, "v1.2.0", ""); err == nil || !strings.Contains(err.Error(), "config rejected") {
		t.Fatal(err)
	}
	if u.Current() != "v1.0.0" || len(u.Installed()) != 1 {
		t.Fatal(u.Current(), u.Installed())
	}
	if _, err := u.Install(ctx, "../etc", ""); err == nil {
		t.Fatal("odd tag accepted")
	}
	u.GitHub.Repo = func() (string, string) { return "me/bot", "ghp_wrongwrongwrongwrongwrong" }
	if _, err := u.Install(ctx, "v1.3.0", ""); err == nil || !strings.Contains(err.Error(), "token") {
		t.Fatal(err)
	}
}

func TestPruneKeepsReferencedAndRecent(t *testing.T) {
	u := newLayout(t, fakeGitHub(t, nil))
	ctx := context.Background()
	for i, tag := range []string{"v1.1.0", "v1.2.0", "v1.3.0", "v1.4.0"} {
		if _, err := u.Install(ctx, tag, ""); err != nil {
			t.Fatal(err)
		}
		u.Confirm()
		// Distinct modification times order the versions.
		at := time.Now().Add(time.Duration(i+1) * time.Second)
		_ = os.Chtimes(filepath.Join(u.Root, releaseDir, tag), at, at)
	}
	got := u.Installed()
	if len(got) != keep || got[0] != "v1.4.0" || u.ReadState().Previous != "v1.3.0" {
		t.Fatal(got, u.ReadState())
	}
}

// TestPrestartRollsBack runs deploy/prestart.sh as systemd would.
func TestPrestartRollsBack(t *testing.T) {
	u := newLayout(t, fakeGitHub(t, nil))
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	if _, err := u.Install(context.Background(), "v1.1.0", "42"); err != nil {
		t.Fatal(err)
	}
	script, _ := filepath.Abs("../../deploy/prestart.sh")
	run := func() {
		cmd := exec.Command("sh", script)
		cmd.Env = append(os.Environ(), "NANOAGENT_STATE="+u.Root)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	for i := 1; i <= 3; i++ { // three starts that never got confirmed
		run()
		if u.Current() != "v1.1.0" || u.ReadState().Attempts != i {
			t.Fatalf("start %d: %s %+v", i, u.Current(), u.ReadState())
		}
	}
	run()
	if u.Current() != "v1.0.0" {
		t.Fatal("not rolled back:", u.Current())
	}
	text, chat := u.Startup()
	if chat != "42" || !strings.Contains(text, "v1.1.0 no llegó a arrancar") || !strings.Contains(text, "v1.0.0") {
		t.Fatal(text, chat)
	}
	if text, _ := u.Startup(); text != "" {
		t.Fatal("announced twice")
	}
	run() // nothing pending: no change
	if u.Current() != "v1.0.0" {
		t.Fatal(u.Current())
	}
}

func TestStateIgnoresOddValues(t *testing.T) {
	u := &Updater{Root: t.TempDir()}
	_ = os.WriteFile(filepath.Join(u.Root, stateFile), []byte("previous=../../x\npending=v1\nchat=12;rm\nattempts=x\n"), 0o600)
	if s := u.ReadState(); s.Previous != "" || s.Pending != "v1" || s.Chat != "" || s.Attempts != 0 {
		t.Fatalf("%+v", s)
	}
	if sumOK, _ := sumFor([]byte("zz  a\n"+strings.Repeat("a", 64)+"  *nanoagent-test\n"), asset); sumOK != strings.Repeat("a", 64) {
		t.Fatal(sumOK)
	}
	if ValidRepo("me/bot") != nil || ValidRepo("me/../x/y") == nil || ValidToken("ghp_short") == nil {
		t.Fatal("validation")
	}
}
