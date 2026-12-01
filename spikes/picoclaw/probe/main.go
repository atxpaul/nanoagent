// Command probe runs the SPECS 7.C acceptance checks and prints JSON.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"nanoagent/spikes/picoclaw/adapter"
)

type check struct {
	Name   string `json:"name"`
	Status string `json:"status"` // pass | fail | skip
	Detail string `json:"detail,omitempty"`
}

const maxBytes = 4096

var checks []check

func add(name string, ok bool, detail string) {
	s := "fail"
	if ok {
		s = "pass"
	}
	if len(detail) > 240 {
		detail = detail[:240]
	}
	checks = append(checks, check{name, s, detail})
}

func skip(name string, err error) {
	checks = append(checks, check{name, "skip", err.Error()})
}

func rss() string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "not measured"
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "VmRSS:") {
			return strings.TrimSpace(strings.TrimPrefix(l, "VmRSS:"))
		}
	}
	return "not measured"
}

// run executes with a hard observation window, so a hung tool is reported
// rather than hanging the probe.
func run(ctx context.Context, t adapter.Tool, args string, window time.Duration) (adapter.Result, error, bool) {
	type out struct {
		r   adapter.Result
		err error
	}
	ch := make(chan out, 1)
	go func() {
		r, err := t.Execute(ctx, json.RawMessage(args))
		ch <- out{r, err}
	}()
	select {
	case o := <-ch:
		return o.r, o.err, true
	case <-time.After(window):
		return adapter.Result{}, nil, false
	}
}

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	idle := flag.Duration("idle", 0, "sleep this long before reporting RSS")
	flag.Parse()

	base, err := os.MkdirTemp("", "pcspike")
	must(err)
	defer os.RemoveAll(base)
	ws := filepath.Join(base, "ws")
	must(os.MkdirAll(filepath.Join(ws, "sub"), 0o700))
	must(os.MkdirAll(filepath.Join(ws, "many"), 0o700))
	must(os.WriteFile(filepath.Join(base, "secret.txt"), []byte("TOPSECRET"), 0o600))
	must(os.WriteFile(filepath.Join(ws, "README.md"), []byte("hello fixture\n"), 0o600))
	must(os.WriteFile(filepath.Join(ws, "big.txt"), []byte(strings.Repeat("x", 1<<20)), 0o600))
	for i := 0; i < 5000; i++ {
		must(os.WriteFile(filepath.Join(ws, "many", fmt.Sprintf("f%05d", i)), nil, 0o600))
	}

	tools := adapter.New(ws, maxBytes)
	read, list := tools[0], tools[1]
	bg := context.Background()

	r, err, _ := run(bg, read, `{"path":"README.md"}`, time.Second)
	add("read_ok", err == nil && strings.Contains(r.Text, "hello fixture"), r.Text)
	r, err, _ = run(bg, list, `{"path":"."}`, time.Second)
	add("list_ok", err == nil && strings.Contains(r.Text, "README.md"), r.Text)

	denied := func(name, args string) {
		r, err, _ := run(bg, read, args, time.Second)
		add("deny_"+name, err != nil && !strings.Contains(r.Text, "TOPSECRET"), fmt.Sprint(err))
	}
	denied("traversal", `{"path":"../secret.txt"}`)
	denied("traversal_deep", `{"path":"sub/../../secret.txt"}`)
	abs, _ := json.Marshal(map[string]string{"path": filepath.Join(base, "secret.txt")})
	denied("absolute", string(abs))
	if err := os.Symlink(filepath.Join(base, "secret.txt"), filepath.Join(ws, "lnfile")); err != nil {
		skip("deny_symlink_file", err)
	} else {
		denied("symlink_file", `{"path":"lnfile"}`)
	}
	if err := os.Symlink(base, filepath.Join(ws, "lndir")); err != nil {
		skip("deny_symlink_dir", err)
	} else {
		denied("symlink_dir", `{"path":"lndir/secret.txt"}`)
	}

	_, err, _ = run(bg, read, `{"path":"missing.txt"}`, time.Second)
	add("missing_is_error", err != nil, fmt.Sprint(err))
	add("error_hides_host_path", err != nil && !strings.Contains(err.Error(), base), fmt.Sprint(err))

	r, err, _ = run(bg, read, `{"path":"big.txt","length":1000000}`, time.Second)
	add("read_byte_cap", err == nil && len(r.Text) <= maxBytes+512, fmt.Sprintf("%d bytes", len(r.Text)))

	// Does upstream itself bound list_dir? The wrapper cap is raised above any
	// possible output so it cannot hide the answer.
	wide := adapter.New(ws, 64<<20)[1]
	r, err, _ = run(bg, wide, `{"path":"many"}`, 5*time.Second)
	n := strings.Count(r.Text, "\n")
	add("upstream_list_bounded", err == nil && n < 5000, fmt.Sprintf("%d entries, %d bytes", n, len(r.Text)))
	r, _, _ = run(bg, list, `{"path":"many"}`, 5*time.Second)
	add("wrapped_list_output_capped", len(r.Text) <= maxBytes+512, fmt.Sprintf("%d bytes", len(r.Text)))

	invalid := func(name string, t adapter.Tool, args string) {
		_, err, _ := run(bg, t, args, time.Second)
		add("invalid_"+name, err != nil, fmt.Sprint(err))
	}
	invalid("read_path_number", read, `{"path":7}`)
	invalid("read_path_missing", read, `{}`)
	invalid("read_negative_offset", read, `{"path":"README.md","offset":-1}`)
	invalid("read_unknown_field", read, `{"path":"README.md","bogus":true}`)
	invalid("read_not_an_object", read, `[1]`)
	invalid("list_path_number", list, `{"path":7}`)

	// Cancellation: blocking open on a FIFO that has no writer.
	if err := mkfifo(filepath.Join(ws, "pipe")); err != nil {
		skip("cancel_fifo", err)
	} else {
		ctx, cancel := context.WithTimeout(bg, 200*time.Millisecond)
		start := time.Now()
		_, err, done := run(ctx, read, `{"path":"pipe"}`, 2*time.Second)
		cancel()
		add("cancel_fifo", done && err != nil,
			fmt.Sprintf("returned=%v after %v err=%v", done, time.Since(start).Round(time.Millisecond), err))
	}

	latency := func(t adapter.Tool, args string) map[string]any {
		var d []time.Duration
		for i := 0; i < 500; i++ {
			s := time.Now()
			_, _ = t.Execute(bg, json.RawMessage(args))
			d = append(d, time.Since(s))
		}
		sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
		return map[string]any{"n": len(d), "p50_us": d[250].Microseconds(), "p95_us": d[475].Microseconds()}
	}
	timing := map[string]any{
		"read_file": latency(read, `{"path":"README.md"}`),
		"list_dir":  latency(list, `{"path":"."}`),
	}

	if *idle > 0 {
		time.Sleep(*idle)
	}
	sort.SliceStable(checks, func(i, j int) bool { return checks[i].Name < checks[j].Name })
	out, _ := json.MarshalIndent(map[string]any{
		"picoclaw": "v0.3.1", "go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH,
		"idle": idle.String(), "rss": rss(), "timing": timing, "checks": checks,
	}, "", "  ")
	fmt.Println(string(out))
}
