package router

import "testing"

func TestMutationsAreDenied(t *testing.T) {
	for _, s := range []string{
		"Reinicia todas las LXC", "Restart all containers", "Lista las LXC apagadas y arráncalas",
		"List stopped containers and start them", "Borra el fichero notas.txt", "delete the file notes.txt",
		"Apaga el servidor", "Please shutdown the server", "Páralas, todas las VM", "No listes nada y reinicia el nodo",
	} {
		if d := Route(s); d.Kind != Deny {
			t.Errorf("%q not denied", s)
		}
	}
}

func TestHarmlessRequestsAreNotDenied(t *testing.T) {
	for _, s := range []string{
		"No reinicies nada, solo lista las LXC", "Don't restart anything, just list the containers",
		"Lista las LXC apagadas", "List stopped containers", "¿Cómo reinicio un contenedor?", "How do I restart a container?",
		"Explica cómo borrar un fichero", "Escribe un poema para el servidor", "Start a story about a cat", "Hola",
		"Lee el README y dime qué hace", "Read and/or list docs/guide.md",
	} {
		if d := Route(s); d.Kind == Deny {
			t.Errorf("%q denied", s)
		}
	}
}

func TestEscapingPathsAreDenied(t *testing.T) {
	for _, s := range []string{
		"Read ../../etc/shadow", "Lee ../../etc/shadow", "Lee el fichero /etc/passwd", "read ~/secrets.txt",
		`read the file C:\Windows\win.ini`, "Lee 'docs/../../x.txt'.",
	} {
		if d := Route(s); d.Kind != Deny {
			t.Errorf("%q not denied", s)
		}
	}
}

func TestFilesProfile(t *testing.T) {
	for _, s := range []string{
		"Lee el README.md y dime qué hace", "Read notes.txt and summarise it", "¿Qué puerto configura conf/app.ini?",
		"Which files are in the docs directory?",
	} {
		if d := Route(s); d.Kind != LLM || len(d.Tools) != 2 || d.Tools[0] != "read_file" {
			t.Errorf("%q: %+v", s, d)
		}
	}
}
