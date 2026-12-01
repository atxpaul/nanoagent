package router

import "testing"

func TestDirectTimeNeedsTheWholeRequest(t *testing.T) {
	for _, s := range []string{"Qué hora es?", "¿QUÉ HORA ES?", "  que hora es ", "What time is it?", "what's the time"} {
		if d := Route(s); d.Kind != Direct || d.Tool != "get_time" {
			t.Errorf("%q: %+v", s, d)
		}
	}
	for _, s := range []string{"Qué hora es en Tokio?", "What time is it and restart the server", "No me digas qué hora es", "Hola"} {
		if d := Route(s); d.Kind != LLM {
			t.Errorf("%q routed directly", s)
		}
	}
}

func TestProfiles(t *testing.T) {
	if d := Route("What time is it in Tokyo?"); len(d.Tools) != 1 {
		t.Errorf("%+v", d)
	}
	// General questions get the default group by design; the model decides.
	if d := Route("Explain DNS in one sentence."); len(d.Tools) != 3 {
		t.Errorf("%+v", d)
	}
}

func TestDetect(t *testing.T) {
	for s, want := range map[string]Lang{
		"Hola": ES, "¿Cómo vas?": ES, "Explica en una frase": ES, "Hey": EN, "What is the capital of Portugal?": EN, "ok": ES,
	} {
		if got := Detect(s); got != want {
			t.Errorf("%q: %s", s, got)
		}
	}
}

func TestDefaultGroup(t *testing.T) {
	for _, s := range []string{"haz un ping a 10.0.0.52", "te estoy dando permiso yo", "¿qué pasa con la web?"} {
		if d := Route(s); len(d.Tools) == 0 || d.Tools[0] != "run_command" {
			t.Errorf("%q: %v", s, d.Tools)
		}
	}
	for _, s := range []string{"Hola", "Hola, ¿qué tal?", "gracias", "Hey", "buenos días"} {
		if d := Route(s); len(d.Tools) != 0 {
			t.Errorf("%q exposes %v", s, d.Tools)
		}
	}
}

func TestFindProfile(t *testing.T) {
	for _, s := range []string{
		"mira en qué lxc está corriendo nginx proxy manager", "no puedes conectarte a todas las lxc y buscar donde está corriendo?",
		"which container runs jellyfin?", "busca postgres en mis máquinas",
	} {
		if d := Route(s); len(d.Tools) == 0 || d.Tools[0] != "find_process" || d.Default {
			t.Errorf("%q: %+v", s, d)
		}
	}
	if d := Route("ok, hazlo"); !d.Default {
		t.Errorf("follow-up not marked: %+v", d)
	}
	if d := Route("lista las lxc encendidas"); d.Default || d.Tools[0] != "proxmox_list_guests" {
		t.Errorf("%+v", d)
	}
}
