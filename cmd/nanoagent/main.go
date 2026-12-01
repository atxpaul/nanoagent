// Command nanoagent is a local-first agent for small language models.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"nanoagent/internal/admin"
	"nanoagent/internal/agent"
	"nanoagent/internal/channel/telegram"
	"nanoagent/internal/config"
	ctxbudget "nanoagent/internal/context"
	"nanoagent/internal/llm"
	"nanoagent/internal/policy"
	"nanoagent/internal/session"
	"nanoagent/internal/store"
	"nanoagent/internal/tools"
	"nanoagent/internal/tools/native"
	"nanoagent/internal/tools/proxmox"
	"nanoagent/internal/tools/remote"
	"nanoagent/internal/update"
)

const usage = `usage: nanoagent <command> [flags]

  chat        talk to the agent in the terminal (or: chat "question")
  run         run the configured channels
  check       test the configured integrations (no secrets are printed)
  config      list tool settings, as /config does (secrets hidden)
  tools list  list the enabled tools
  bench       measure the model backend directly
  version     print the version
  rollback    switch to the previous installed version (restart the service after)`

// version is set at build time: -ldflags "-X main.version=v1.2.3".
var version = "dev"

// configPath is the --config given to this process, for validating updates.
var configPath string

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := dispatch(ctx, os.Args[1:])
	stop()
	if errors.Is(err, telegram.ErrRestart) {
		// A non-zero status: systemd restarts the service (Restart=on-failure).
		fmt.Fprintln(os.Stderr, "nanoagent: restarting on request")
		os.Exit(3)
	}
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "nanoagent:", err)
		os.Exit(1)
	}
}

func dispatch(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "chat":
		return runChat(ctx, args[1:])
	case "run":
		return runDaemon(ctx, args[1:])
	case "bench":
		return runBench(ctx, args[1:])
	case "config":
		c, _, err := load("config", args[1:])
		if err != nil {
			return err
		}
		ap, err := build(c)
		if err != nil {
			return err
		}
		fmt.Println(ap.settings.Handle(ctx, "/config").Reply) // never reveals secrets
		return nil
	case "check":
		c, _, err := load("check", args[1:])
		if err != nil {
			return err
		}
		ap, err := build(c)
		if err != nil {
			return err
		}
		fmt.Println(ap.settings.Handle(ctx, "/check").Reply)
		return nil
	case "version":
		fmt.Println(version)
		return nil
	case "rollback":
		c, _, err := load("rollback", args[1:])
		if err != nil {
			return err
		}
		ap, err := build(c)
		if err != nil {
			return err
		}
		from, to, err := ap.updater.Rollback("")
		if err != nil {
			return err
		}
		fmt.Printf("current: %s -> %s (restart the service to apply)\n", from, to)
		return nil
	case "tools":
		if len(args) > 1 && args[1] == "list" {
			return listTools(args[2:])
		}
	}
	return errors.New(usage)
}

// load parses --config. Without it the built-in defaults apply.
func load(name string, args []string) (config.Config, []string, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	path := fs.String("config", "", "configuration file")
	if err := fs.Parse(args); err != nil {
		return config.Config{}, nil, err
	}
	if *path == "" {
		return config.Default(), fs.Args(), nil
	}
	configPath = *path
	c, err := config.Load(*path, os.Getenv)
	return c, fs.Args(), err
}

// helpText lists what this build can do: only enabled tools and commands.
func helpText(reg *tools.Registry, ssh, updates bool) string {
	var b strings.Builder
	b.WriteString("Escríbeme en lenguaje normal. Por ejemplo:\n")
	ex := []string{}
	if reg.Has("proxmox_list_guests") {
		ex = append(ex, "¿qué LXC están encendidas? ¿cuál usa más RAM?")
	}
	if reg.Has("proxmox_list_tasks") {
		ex = append(ex, "¿ha fallado algún backup esta semana?")
	}
	if reg.Has("find_process") {
		ex = append(ex, "¿en qué LXC corre nginx?")
	}
	if reg.Has("run_command") {
		ex = append(ex, "haz un ping a 1.1.1.1 · ¿cuánto disco libre hay en node1?")
	}
	if reg.Has("proxmox_change") {
		ex = append(ex, "crea una LXC con debian 12")
	}
	if reg.Has("get_time") {
		ex = append(ex, "¿qué hora es en Tokio?")
	}
	for _, e := range ex {
		b.WriteString("• " + e + "\n")
	}
	if reg.Has("run_command") || reg.Has("proxmox_change") {
		b.WriteString("Lo que cambia algo te pide confirmación con botones antes de ejecutarse.\n")
	}
	b.WriteString("\nConversación\n" +
		"/reset — empezar de cero\n" +
		"/cancel — parar lo que esté haciendo\n" +
		"/restart — reiniciar el agente\n" +
		"\nAjustes (se guardan cifrados)\n" +
		"/config — ver ajustes, secretos ocultos\n" +
		"/showconfig — ver los valores reales; se borra en 60 s\n" +
		"/set <clave> <valor> — guardar (tu mensaje se borra)\n" +
		"/unset <clave> — borrar un ajuste\n" +
		"/check — probar Proxmox y SSH")
	if ssh {
		b.WriteString("\n\nSSH\n" +
			"/sshkey — clave pública para authorized_keys\n" +
			"/trust <máquina> — confiar en su huella, tras /check")
	}
	if updates {
		b.WriteString("\n\nVersiones\n" +
			"/version — versión en marcha y las instaladas\n" +
			"/update — instalar la última release (o /update v1.2.3)\n" +
			"/rollback — volver a la versión anterior")
	}
	return b.String()
}

type app struct {
	agent    *agent.Agent
	help     string
	updater  *update.Updater
	settings *admin.Settings
	log      *slog.Logger
}

func build(c config.Config) (*app, error) {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(c.Observability.LogLevel)); err != nil {
		return nil, err
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))

	loc := time.Local
	if c.Tools.Timezone != "" {
		l, err := time.LoadLocation(c.Tools.Timezone)
		if err != nil {
			return nil, err
		}
		loc = l
	}
	// The interface stays nil, not a typed nil, when there is no store.
	var reader tools.SettingsReader = noSettings{}
	var st *store.Store
	if c.Store.Path != "" {
		key, err := store.ParseKey(c.Store.Key)
		if err != nil {
			return nil, err
		}
		if st, err = store.Open(c.Store.Path, key); err != nil {
			return nil, err
		}
		reader = st
	}
	available := []tools.Tool{
		native.Clock{Local: loc, Now: time.Now},
		proxmox.ListGuests{Store: reader}, proxmox.ListNodes{Store: reader}, proxmox.ListStorage{Store: reader},
		proxmox.ListTasks{Store: reader, Local: loc}, proxmox.Get{Store: reader}, proxmox.ListTemplates{Store: reader},
		proxmox.Write{Store: reader},
	}
	// Commands need the store for their key and trusted host keys.
	var ssh *remote.Client
	if st != nil {
		ssh = &remote.Client{Store: st}
		available = append(available, remote.RunCommand{Client: ssh}, remote.FindProcess{Client: ssh})
	}
	if c.Tools.Workspace != "" {
		// Kept open for the life of the process.
		ws, err := native.OpenWorkspace(c.Tools.Workspace)
		if err != nil {
			return nil, err
		}
		available = append(available, native.ReadFile{WS: ws}, native.ListDir{WS: ws})
	}
	reg := tools.NewRegistry()
	var settings []tools.Setting
	for _, want := range c.Tools.Enabled {
		found := false
		for _, t := range available {
			if t.Spec().Name == want {
				found = true
				if err := reg.Register(t); err != nil {
					return nil, err
				}
				if cf, ok := t.(tools.Configurable); ok {
					settings = append(settings, cf.Settings()...)
				}
			}
		}
		if !found {
			return nil, fmt.Errorf("tools.enabled: %q is not available in this build", want)
		}
	}
	var adminStore admin.Store
	var notes func() string
	if st != nil {
		adminStore = st
		settings = append(settings, agent.NotesSetting)
		notes = func() string { v, _ := st.Get(agent.NotesSetting.Key); return v }
		settings = append(settings, update.Settings()...)
	}
	model := llm.NewLlamaCPP(llm.Config{
		BaseURL: c.Model.BaseURL, Model: c.Model.Name, Temperature: c.Model.Temperature,
		Reasoning: c.Model.Reasoning, ReasoningControl: c.Model.ReasoningControl,
	})
	pol := policy.New([]string{"cli", "telegram"}, c.Tools.Enabled)
	a := (&agent.Agent{
		Model: model, Counter: ctxbudget.Counter{Exact: model}, Registry: reg,
		Executor: tools.NewExecutor(reg, pol, c.Agent.ToolTimeout, 4096),
		Policy:   pol, Sessions: session.NewStore(c.Session.IdleTTL, time.Now), Log: log, Notes: notes,
		Limits: agent.Limits{
			LLMCalls: c.Agent.MaxLLMCalls, ToolCalls: c.Agent.MaxToolCalls, ExposedTools: c.Agent.MaxExposedTools,
			Generated: c.Agent.MaxGeneratedTokens, Output: c.Model.MaxOutputTokens, Answer: c.Model.MaxAnswerTokens,
			Input: c.Model.MaxInputTokens, History: c.Session.HistoryTokenBudget, Turn: c.Agent.TurnTimeout,
		},
	}).Init()
	checks := map[string]admin.Check{}
	if slices.ContainsFunc(c.Tools.Enabled, func(n string) bool { return strings.HasPrefix(n, "proxmox_") }) {
		checks["proxmox"] = func(ctx context.Context) string { return proxmox.Check(ctx, reader) }
	}
	commands := map[string]admin.Command{}
	if ssh != nil && (reg.Has("run_command") || reg.Has("find_process")) {
		checks["ssh"] = ssh.Check
		commands["/sshkey"] = func(context.Context, string) string {
			k, err := ssh.PublicKey()
			if err != nil {
				return "No he podido preparar la clave / Could not prepare the key."
			}
			return "Añade esta línea a ~/.ssh/authorized_keys de cada máquina / Add this line to each machine's ~/.ssh/authorized_keys:\n\n" + k
		}
		commands["/trust"] = func(_ context.Context, name string) string {
			fp, err := ssh.Trust(name)
			if err != nil {
				return err.Error()
			}
			return "Confiando en / Trusting " + name + ": " + fp
		}
	}
	// Versions live next to the store, in the service's state directory.
	upd := &update.Updater{Version: version, Config: configPath, Now: time.Now}
	if st != nil {
		upd.Root = filepath.Dir(c.Store.Path)
		upd.GitHub = &update.GitHub{Repo: func() (string, string) {
			r, _ := st.Get("github.repo")
			t, _ := st.Get("github.token")
			return r, t
		}}
	}
	help := helpText(reg, commands["/sshkey"] != nil, upd.Enabled())
	return &app{a, help, upd, admin.New(adminStore, settings, checks, commands), log}, nil
}

type noSettings struct{}

func (noSettings) Get(string) (string, bool) { return "", false }

func runChat(ctx context.Context, args []string) error {
	c, rest, err := load("chat", args)
	if err != nil {
		return err
	}
	if c.Observability.LogLevel == "info" {
		c.Observability.LogLevel = "error" // keep the conversation readable
	}
	ap, err := build(c)
	if err != nil {
		return err
	}
	a := ap.agent
	id := policy.Identity{Channel: "cli", User: "local", Chat: "local"}
	if len(rest) > 0 {
		r, err := a.Handle(ctx, id, strings.Join(rest, " "))
		fmt.Println(r.Text)
		return err
	}
	in := bufio.NewScanner(os.Stdin)
	for {
		fmt.Print("> ")
		if !in.Scan() || ctx.Err() != nil {
			fmt.Println()
			return in.Err()
		}
		switch line := strings.TrimSpace(in.Text()); line {
		case "":
		case "/exit":
			return nil
		case "/reset":
			a.Sessions.Reset(id)
		default:
			r, _ := a.Handle(ctx, id, line) // the reply already explains failures
			fmt.Println(r.Text)
		}
	}
}

func runDaemon(ctx context.Context, args []string) error {
	c, _, err := load("run", args)
	if err != nil {
		return err
	}
	if !c.Channels.Telegram.Enabled {
		return errors.New("no channel is enabled")
	}
	ap, err := build(c)
	if err != nil {
		return err
	}
	a, log := ap.agent, ap.log
	t := c.Channels.Telegram
	var ad *telegram.Adapter
	cfg := telegram.Config{
		Token: t.Token, Allow: policy.NewTelegram(t.AllowedUserIDs, t.AllowedChatIDs),
		QueueCapacity: c.Agent.QueueCapacity, Reset: a.Sessions.Reset, Log: log, Help: ap.help,
		Command: func(ctx context.Context, text string) telegram.CommandResult {
			if reply, approval, ok := ap.updater.Command(ctx, text); ok {
				return telegram.CommandResult{Reply: reply, Approval: approval}
			}
			r := ap.settings.Handle(ctx, text)
			if r.Outcome != "" {
				// The key name and outcome only: values never reach the log.
				name, _, _ := strings.Cut(text, " ")
				log.Info("setting", "command", name, "key", r.Key, "outcome", r.Outcome)
			}
			return telegram.CommandResult{Reply: r.Reply, Delete: r.Delete, Ephemeral: r.Ephemeral}
		},
		Handle: func(ctx context.Context, id policy.Identity, text string) telegram.Response {
			r, _ := a.Handle(ctx, id, text)
			return telegram.Response{Text: r.Text, Approval: r.Approval}
		},
		Approve: func(ctx context.Context, id policy.Identity, approval string, ok bool) telegram.Response {
			if !ok {
				if text, mine := update.Cancelled(approval); mine {
					return telegram.Response{Text: text}
				}
			} else if text, restart, mine := ap.updater.Apply(ctx, approval, id.Chat); mine {
				log.Info("update", "approval", approval, "restart", restart)
				return telegram.Response{Text: text, Restart: restart}
			}
			r, _ := a.Approve(ctx, id, approval, ok)
			return telegram.Response{Text: r.Text}
		},
	}
	// After the first successful poll: report an automatic rollback, and once
	// the agent has stayed up, confirm a pending update.
	cfg.Ready = func() {
		send := func(chat, text string) {
			if id, err := strconv.ParseInt(chat, 10, 64); err == nil && text != "" {
				ad.Send(ctx, id, text)
			}
		}
		if text, chat := ap.updater.Startup(); text != "" {
			log.Warn("update", "event", "rolled_back")
			send(chat, text)
		}
		go func() {
			select {
			case <-time.After(20 * time.Second):
			case <-ctx.Done():
				return
			}
			if v, chat := ap.updater.Confirm(); v != "" {
				log.Info("update", "event", "confirmed", "version", v)
				send(chat, update.Confirmed(v))
			}
		}()
	}
	ad = telegram.New(cfg)
	log.Info("started", "channel", "telegram", "version", version)
	err = ad.Run(ctx)
	if errors.Is(err, telegram.ErrRestart) {
		log.Info("stopped", "reason", "restart")
		return err
	}
	log.Info("stopped")
	return err
}

func listTools(args []string) error {
	c, _, err := load("tools list", args)
	if err != nil {
		return err
	}
	ap, err := build(c)
	if err != nil {
		return err
	}
	for _, s := range ap.agent.Registry.Specs() {
		fmt.Printf("%s\t%s\n", s.Name, s.Description)
	}
	return nil
}
