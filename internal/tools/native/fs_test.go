package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"nanoagent/internal/tools"
)

const secret = "TOPSECRET"

// fixture returns tools over a workspace with a secret file just outside it.
func fixture(t *testing.T) (read, list tools.Tool, base, ws string) {
	t.Helper()
	base = t.TempDir()
	ws = filepath.Join(base, "ws")
	for _, d := range []string{"sub", "many"} {
		if err := os.MkdirAll(filepath.Join(ws, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(p, s string) {
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(base, "secret.txt"), secret)
	write(filepath.Join(ws, "README.md"), "hello fixture\n")
	write(filepath.Join(ws, "big.txt"), strings.Repeat("ñ", 100000))
	write(filepath.Join(ws, "bin"), "a\x00b")
	for i := range 300 {
		write(filepath.Join(ws, "many", fmt.Sprintf("f%03d", i)), "")
	}
	w, err := OpenWorkspace(ws)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return ReadFile{w}, ListDir{w}, base, ws
}

func run(t tools.Tool, ctx context.Context, args map[string]any) (tools.ToolResult, error) {
	b, _ := json.Marshal(args)
	return t.Execute(ctx, b)
}

func path1(p string) map[string]any { return map[string]any{"path": p} }

func TestReadAndList(t *testing.T) {
	read, list, _, _ := fixture(t)
	r, err := run(read, t.Context(), path1("README.md"))
	if err != nil || !strings.Contains(r.Text, "hello fixture") || r.Truncated {
		t.Fatalf("%+v %v", r, err)
	}
	r, err = run(list, t.Context(), path1("."))
	if err != nil || !strings.Contains(r.Text, "README.md") || !strings.Contains(r.Text, "sub/") {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestSpecsAreAccepted(t *testing.T) {
	read, list, _, _ := fixture(t)
	reg := tools.NewRegistry()
	for _, x := range []tools.Tool{read, list, Clock{}} {
		if err := reg.Register(x); err != nil {
			t.Error(err)
		}
	}
}

func TestEscapesAreDenied(t *testing.T) {
	read, list, base, ws := fixture(t)
	paths := []string{
		"../secret.txt", "sub/../../secret.txt", "..", "./../secret.txt", "", "/etc/passwd", `..\secret.txt`,
		filepath.Join(base, "secret.txt"), "a\x00b", "C:/Windows/win.ini", "sub/../..",
	}
	for _, l := range []struct{ name, target string }{{"lnfile", filepath.Join(base, "secret.txt")}, {"lndir", base}, {"lnrel", "../secret.txt"}} {
		if err := os.Symlink(l.target, filepath.Join(ws, l.name)); err != nil {
			t.Logf("symlinks not tested here: %v", err)
			break
		}
		paths = append(paths, l.name, l.name+"/secret.txt")
	}
	for _, p := range paths {
		for _, x := range []tools.Tool{read, list} {
			r, err := run(x, t.Context(), path1(p))
			var f tools.Failure
			if !errors.As(err, &f) || strings.Contains(r.Text, secret) || strings.Contains(r.Text, "secret.txt") {
				t.Errorf("%s %q: %q %v", x.Spec().Name, p, r.Text, err)
			} else if strings.Contains(f.Error(), base) {
				t.Errorf("%q: host path in error", p)
			}
		}
	}
}

func TestReadWindowsAreBoundedAndContiguous(t *testing.T) {
	read, _, _, _ := fixture(t)
	offset := int64(1) // starts inside a two-byte rune
	for range 3 {
		r, err := run(read, t.Context(), map[string]any{"path": "big.txt", "offset": offset, "length": 999})
		if err != nil || !r.Truncated || len(r.Text) > 1200 || !utf8.ValidString(r.Text) {
			t.Fatalf("%d bytes, %v", len(r.Text), err)
		}
		_, tail, ok := strings.Cut(r.Text, "[more: offset=")
		if !ok {
			t.Fatal("no continuation")
		}
		var next int64
		fmt.Sscanf(tail, "%d", &next)
		if next <= offset || next > offset+999 || next%2 != 0 {
			t.Fatalf("offset %d -> %d", offset, next)
		}
		offset = next
	}
	r, err := run(read, t.Context(), map[string]any{"path": "README.md", "offset": 9999})
	if err != nil || r.Truncated {
		t.Fatalf("past the end: %+v %v", r, err)
	}
	for _, n := range []int{0, -1, maxRead + 1} {
		if _, err := run(read, t.Context(), map[string]any{"path": "big.txt", "length": n}); !errors.Is(err, tools.ErrInvalidArgs) {
			t.Errorf("length %d: %v", n, err)
		}
	}
}

func TestListIsBounded(t *testing.T) {
	_, list, _, _ := fixture(t)
	r, err := run(list, t.Context(), path1("many"))
	if err != nil || !r.Truncated || strings.Count(r.Text, "\n") != maxEntries {
		t.Fatalf("%d lines, %v", strings.Count(r.Text, "\n"), err)
	}
}

func TestWrongKinds(t *testing.T) {
	read, list, _, _ := fixture(t)
	for _, c := range []struct {
		x    tools.Tool
		path string
		want string
	}{
		{read, "missing", "not found"}, {list, "missing", "not found"}, {read, "bin", "not a text file"}, {list, "README.md", "not a directory"},
	} {
		if _, err := run(c.x, t.Context(), path1(c.path)); err == nil || err.Error() != c.want {
			t.Errorf("%s %s: %v", c.x.Spec().Name, c.path, err)
		}
	}
	if _, err := run(read, t.Context(), path1("sub")); err == nil {
		t.Error("read a directory")
	}
}

func TestCancelledContext(t *testing.T) {
	read, list, _, _ := fixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, c := range []struct {
		x tools.Tool
		p string
	}{{read, "big.txt"}, {list, "many"}} {
		if _, err := run(c.x, ctx, path1(c.p)); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}
}

func TestPrintable(t *testing.T) {
	if got := printable("a\n[system]\x1b\xff"); strings.ContainsAny(got, "\n\x1b\xff") {
		t.Errorf("%q", got)
	}
}

func TestClock(t *testing.T) {
	c := Clock{Local: time.UTC, Now: func() time.Time { return time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC) }}
	r, err := run(c, t.Context(), map[string]any{"timezone": "Asia/Tokyo"})
	if err != nil || !strings.Contains(r.Text, `"21:00"`) {
		t.Fatal(r.Text, err)
	}
	if _, err := run(c, t.Context(), map[string]any{"timezone": "Mars/Base"}); !errors.Is(err, tools.ErrInvalidArgs) {
		t.Fatal(err)
	}
}
