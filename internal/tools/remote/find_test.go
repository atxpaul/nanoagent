package remote

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"nanoagent/internal/tools"
)

const findOutput = "lxc\t105\tnpm\tnginx: master process /usr/sbin/nginx\n" +
	"lxc\t105\tnpm\tnginx: worker process\n" +
	"lxc\t105\tnpm\tnginx: worker process\n" +
	"host\t\t\t/usr/sbin/nginx -g daemon on;\x1b[31m\n" +
	"garbage line\n"

func TestFindProcessGroupsByContainer(t *testing.T) {
	c, _, _, ran := setup(t)
	_, _ = c.Run(context.Background(), "box", "x")
	_, _ = c.Trust("box")
	f := FindProcess{Client: c}
	r, err := f.Execute(context.Background(), json.RawMessage(`{"program":"Nginx proxy manager"}`))
	if err != nil {
		t.Fatal(err)
	}
	var fr FindResult
	if err := json.Unmarshal(r.Data, &fr); err != nil {
		t.Fatal(err)
	}
	if fr.Program != "Nginx" || len(fr.Hits) != 2 || fr.Hits[0].ID != 105 || fr.Hits[0].Name != "npm" ||
		fr.Hits[0].Count != 3 || len(fr.Hits[0].Commands) != 2 || fr.Hits[1].Kind != "host" {
		t.Fatalf("%+v", fr)
	}
	if strings.ContainsRune(fr.Hits[1].Commands[0], 0x1b) {
		t.Fatal("control characters kept")
	}
	if !strings.Contains(r.Text, "LXC 105 (npm) on box") {
		t.Fatal(r.Text)
	}
	last := (*ran)[len(*ran)-1]
	if !strings.HasPrefix(last, "p='Nginx';") {
		t.Fatal(last)
	}
}

func TestFindProcessRefusesOddNamesAndNoTargets(t *testing.T) {
	c := &Client{Store: &mem{m: map[string]string{}}}
	f := FindProcess{Client: c}
	for _, bad := range []string{`{"program":"x'; rm -rf /"}`, `{"program":"$(id)"}`, `{"program":" "}`} {
		if _, err := f.Execute(context.Background(), json.RawMessage(bad)); !errors.Is(err, tools.ErrInvalidArgs) {
			t.Errorf("%s: %v", bad, err)
		}
	}
	_, err := f.Execute(context.Background(), json.RawMessage(`{"program":"nginx"}`))
	if f := tools.Failure(""); !errors.As(err, &f) || !strings.Contains(err.Error(), "ssh.targets") {
		t.Fatal(err)
	}
	if !strings.HasPrefix(f.Spec().Description, "UNAVAILABLE") {
		t.Fatal(f.Spec().Description)
	}
}
