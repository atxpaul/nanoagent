package agent

import (
	"context"
	"strings"
	"testing"

	"nanoagent/internal/llm"
	"nanoagent/internal/router"
)

func TestShortFollowUpKeepsTheTools(t *testing.T) {
	a, _ := newAgent(t, &fakeModel{replies: []llm.Completion{text("ok")}})
	d := router.Route("en qué lxc corre nginx")
	a.followUp(me, "en qué lxc corre nginx", &d)
	d = router.Route("ok, hazlo")
	a.followUp(me, "ok, hazlo", &d)
	if d.Tools[0] != "find_process" {
		t.Fatalf("%v", d.Tools)
	}
	d = router.Route("ok, hazlo")
	a.followUp(other, "ok, hazlo", &d)
	if d.Tools[0] != "run_command" {
		t.Fatalf("leaked across sessions: %v", d.Tools)
	}
	long := "y ahora quiero que me expliques bien qué significa latencia"
	d = router.Route(long)
	a.followUp(me, long, &d)
	if d.Tools[0] != "run_command" {
		t.Fatalf("long message kept old tools: %v", d.Tools)
	}
}

func TestScrubHidesToolNames(t *testing.T) {
	a, _ := newAgent(t, &fakeModel{})
	got := a.scrub(router.ES, "Estoy utilizando la función `proxmox_list_guests` para listar")
	if got != "Estoy utilizando la lista de máquinas de Proxmox para listar" {
		t.Fatal(got)
	}
	if a.scrub(router.EN, "I used run_command.") != "I used a command." {
		t.Fatal(a.scrub(router.EN, "I used run_command."))
	}
}

func TestNotesReachTheSystemPrompt(t *testing.T) {
	m := &fakeModel{replies: []llm.Completion{text("En la 105.")}}
	a, _ := newAgent(t, m)
	a.Notes = func() string { return "Nginx Proxy Manager está en la LXC 105." }
	if _, err := a.Handle(context.Background(), me, "Hola"); err != nil {
		t.Fatal(err)
	}
	if s := m.got[0].Messages[0].Content; !strings.HasPrefix(s, System) || !strings.Contains(s, "LXC 105") {
		t.Fatal(s)
	}
	a.Notes = func() string { return strings.Repeat("x", 5000) }
	if len(a.system()) > len(System)+maxNotes+200 {
		t.Fatal("notes not bounded")
	}
}
