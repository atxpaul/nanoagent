package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nanoagent/internal/policy"
	"nanoagent/internal/router"
)

// CommandResult is the answer to an operator command.
type CommandResult struct {
	Reply string
	// Delete removes the operator's message at once: it may hold a secret.
	Delete bool
	// Ephemeral deletes the answer, and the command, after EphemeralTTL.
	Ephemeral bool
	// Approval, when set, shows Run and Cancel buttons; the press reaches
	// Config.Approve with this value.
	Approval string
}

// Response is what the agent answers. Approval, when set, identifies an action
// that waits for the operator: it is shown with Run and Cancel buttons.
type Response struct {
	Text     string
	Approval string
	// Restart stops the adapter after sending Text, as /restart does.
	Restart bool
}

// Handler answers one authenticated message.
type Handler func(ctx context.Context, id policy.Identity, text string) Response

type Config struct {
	API           string // empty for the public API
	Token         string
	Allow         *policy.Telegram
	QueueCapacity int
	Handle        Handler
	Reset         func(policy.Identity)
	// Command handles any other slash command. Commands never reach Handle.
	Command func(ctx context.Context, text string) CommandResult
	// Approve runs or cancels an action after a button press.
	Approve    func(ctx context.Context, id policy.Identity, approval string, ok bool) Response
	Log        *slog.Logger
	MinBackoff time.Duration // zero for one second
	// Help answers /help and /start; empty for a short default.
	Help string
	// Ready runs once, after the first successful poll.
	Ready func()
	// EphemeralTTL is how long messages carrying settings stay visible.
	EphemeralTTL time.Duration // zero for one minute
}

type job struct {
	id       policy.Identity
	chat     int64
	text     string
	approval string // set for a button press instead of a message
	approve  bool
	ctx      context.Context
	cancel   context.CancelFunc
}

type Adapter struct {
	cfg  Config
	c    *client
	jobs chan job

	mu       sync.Mutex
	pending  map[int64][]context.CancelFunc // per chat, for /cancel
	restart  atomic.Bool                    // set by /restart or a Response
	stop     context.CancelFunc             // ends Run's polling
	ready    sync.Once
	expiring sync.WaitGroup // settings messages waiting to be deleted
}

func New(cfg Config) *Adapter {
	if cfg.API == "" {
		cfg.API = DefaultAPI
	}
	if cfg.MinBackoff == 0 {
		cfg.MinBackoff = time.Second
	}
	if cfg.EphemeralTTL == 0 {
		cfg.EphemeralTTL = time.Minute
	}
	return &Adapter{
		cfg:     cfg,
		jobs:    make(chan job, cfg.QueueCapacity),
		pending: map[int64][]context.CancelFunc{},
		c: &client{cfg.API, cfg.Token, &http.Client{
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}},
	}
}

var (
	ErrToken = errors.New("telegram: the token was rejected")
	// ErrRestart asks the caller to exit so the service manager starts it again.
	ErrRestart  = errors.New("telegram: restart requested by the operator")
	errConflict = errors.New("another process is polling this bot")
)

// Run polls until ctx ends. Only a rejected token stops it earlier.
func (a *Adapter) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	a.mu.Lock()
	a.stop = cancel
	a.mu.Unlock()
	var wg sync.WaitGroup
	defer a.expiring.Wait() // runs last: pending deletions finish before exit
	defer wg.Wait()
	defer cancel()
	wg.Go(func() { a.work(ctx) })

	var offset int64
	backoff := a.cfg.MinBackoff
	for ctx.Err() == nil {
		ups, err := a.c.updates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			wait := backoff
			var ae *apiError
			if errors.As(err, &ae) {
				switch ae.Code {
				case http.StatusUnauthorized, http.StatusNotFound:
					return ErrToken
				case http.StatusConflict:
					err = errConflict
				}
				wait = max(wait, ae.RetryAfter)
			}
			a.cfg.Log.Warn("telegram poll failed", "error", err.Error(), "retry_in", wait.String())
			select {
			case <-time.After(wait):
			case <-ctx.Done():
			}
			backoff = min(backoff*2, time.Minute)
			continue
		}
		backoff = a.cfg.MinBackoff
		if a.cfg.Ready != nil {
			a.ready.Do(a.cfg.Ready)
		}
		for _, u := range ups {
			if u.ID < offset {
				continue // already processed
			}
			offset = u.ID + 1
			a.accept(ctx, u)
			if a.restart.Load() {
				break // later updates stay unconfirmed and arrive after the restart
			}
		}
	}
	if a.restart.Load() {
		// Confirm the updates first, or /restart would arrive again on start.
		cctx, ccancel := context.WithTimeout(context.Background(), 10*time.Second)
		if _, err := a.c.updatesWait(cctx, offset, 0); err != nil {
			a.cfg.Log.Warn("telegram could not confirm updates before restarting", "error", err.Error())
		}
		ccancel()
		return ErrRestart
	}
	return nil
}

// requestRestart makes Run return ErrRestart once the current step is done.
func (a *Adapter) requestRestart() {
	a.restart.Store(true)
	a.mu.Lock()
	stop := a.stop
	a.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// Send posts a message the operator did not ask for, such as the result of an
// update after a restart.
func (a *Adapter) Send(ctx context.Context, chat int64, text string) {
	a.reply(ctx, chat, text)
}

func (a *Adapter) accept(ctx context.Context, u update) {
	if cb := u.Callback; cb != nil {
		a.button(ctx, cb)
		return
	}
	m := u.Message
	// Unknown senders get no reply and leave no identifiers in the log.
	if m == nil || m.From == nil || m.From.IsBot || !a.cfg.Allow.Allow(m.From.ID, m.Chat.ID, m.Chat.Type) {
		a.cfg.Log.Debug("telegram update ignored")
		return
	}
	text := strings.TrimSpace(m.Text)
	if text == "" {
		return
	}
	id := policy.Identity{
		Channel: "telegram", User: strconv.FormatInt(m.From.ID, 10), Chat: strconv.FormatInt(m.Chat.ID, 10),
	}
	switch text {
	case "/start", "/help":
		help := a.cfg.Help
		if help == "" {
			help = "Escríbeme tu pregunta / Send me a question.\n/reset /cancel /restart /config /showconfig /set /unset /check"
		}
		a.reply(ctx, m.Chat.ID, help)
		return
	case "/restart":
		a.reply(ctx, m.Chat.ID, "Reiniciando el agente… vuelvo en unos segundos / Restarting, back in a few seconds.")
		a.requestRestart()
		return
	case "/reset":
		a.cfg.Reset(id)
		a.reply(ctx, m.Chat.ID, "Conversación reiniciada / Conversation reset.")
		return
	case "/cancel":
		if a.cancelChat(m.Chat.ID) == 0 {
			a.reply(ctx, m.Chat.ID, "Nada que cancelar / Nothing to cancel.")
		}
		return
	}
	if strings.HasPrefix(text, "/") {
		r := CommandResult{Reply: "Comando desconocido / Unknown command. /help"}
		if a.cfg.Command != nil {
			if c := a.cfg.Command(ctx, text); c.Reply != "" {
				r = c
			}
		}
		if r.Delete && !a.c.delete(ctx, m.Chat.ID, m.MessageID) {
			r.Reply += "\nNo he podido borrar tu mensaje: bórralo tú / Could not delete your message: please delete it."
		}
		if r.Approval != "" {
			a.ask(ctx, m.Chat.ID, r.Reply, r.Approval)
			return
		}
		if !r.Ephemeral {
			a.reply(ctx, m.Chat.ID, r.Reply)
			return
		}
		// Shows secrets: the answer and the command disappear after a while.
		r.Reply += fmt.Sprintf("\n\n⏱ Se borrará en %d s / Deleted in %d s.",
			int(a.cfg.EphemeralTTL.Seconds()), int(a.cfg.EphemeralTTL.Seconds()))
		ids, err := a.c.sendIDs(ctx, m.Chat.ID, r.Reply)
		if err != nil && ctx.Err() == nil {
			a.cfg.Log.Warn("telegram send failed", "error", err.Error())
		}
		if !r.Delete {
			ids = append(ids, m.MessageID)
		}
		a.expire(ctx, m.Chat.ID, ids)
		return
	}
	if m.ReplyTo != nil {
		text = withQuote(text, m.ReplyTo.Text)
	}
	a.enqueue(ctx, job{id: id, chat: m.Chat.ID, text: text})
}

// maxQuote bounds the replied-to text added to a question.
const maxQuote = 600

// withQuote adds the message being replied to, so "this error" in a reply
// refers to something the agent can see.
func withQuote(text, quoted string) string {
	quoted = strings.TrimSpace(quoted)
	if quoted == "" {
		return text
	}
	if r := []rune(quoted); len(r) > maxQuote {
		quoted = string(r[:maxQuote]) + "…"
	}
	return text + router.QuoteMarker + quoted + "»]"
}

// button handles a Run or Cancel press on an approval message.
func (a *Adapter) button(ctx context.Context, cb *callback) {
	if cb.From.IsBot || cb.Message == nil || !a.cfg.Allow.Allow(cb.From.ID, cb.Message.Chat.ID, cb.Message.Chat.Type) {
		a.cfg.Log.Debug("telegram update ignored")
		return
	}
	a.c.answerCallback(ctx, cb.ID)
	verb, approval, ok := strings.Cut(cb.Data, ":")
	if !ok || (verb != "ok" && verb != "no") || a.cfg.Approve == nil {
		return
	}
	// Remove the buttons so the same message cannot be pressed twice.
	a.c.dropButtons(ctx, cb.Message.Chat.ID, cb.Message.MessageID)
	id := policy.Identity{
		Channel: "telegram", User: strconv.FormatInt(cb.From.ID, 10), Chat: strconv.FormatInt(cb.Message.Chat.ID, 10),
	}
	a.enqueue(ctx, job{id: id, chat: cb.Message.Chat.ID, approval: approval, approve: verb == "ok"})
}

func (a *Adapter) enqueue(ctx context.Context, j job) {
	jctx, cancel := context.WithCancel(ctx)
	j.ctx, j.cancel = jctx, cancel
	a.mu.Lock()
	a.pending[j.chat] = append(a.pending[j.chat], cancel)
	a.mu.Unlock()
	select {
	case a.jobs <- j:
	default:
		cancel()
		a.mu.Lock()
		p := a.pending[j.chat]
		a.pending[j.chat] = p[:len(p)-1]
		a.mu.Unlock()
		a.reply(ctx, j.chat, "Estoy ocupado, inténtalo en un momento / Busy, please try again shortly.")
	}
}

func (a *Adapter) cancelChat(chat int64) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := len(a.pending[chat])
	for _, c := range a.pending[chat] {
		c()
	}
	return n
}

// work runs jobs one at a time, in order.
func (a *Adapter) work(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-a.jobs:
			if j.ctx.Err() == nil {
				a.c.typing(j.ctx, j.chat)
			}
			var r Response
			if j.approval != "" {
				r = a.cfg.Approve(j.ctx, j.id, j.approval, j.approve)
			} else {
				r = a.cfg.Handle(j.ctx, j.id, j.text)
			}
			j.cancel()
			a.mu.Lock()
			// Jobs of a chat run in order, so the finished one is the first.
			if p := a.pending[j.chat][1:]; len(p) > 0 {
				a.pending[j.chat] = p
			} else {
				delete(a.pending, j.chat)
			}
			a.mu.Unlock()
			if ctx.Err() == nil {
				if r.Approval != "" {
					a.ask(ctx, j.chat, r.Text, r.Approval)
				} else {
					a.reply(ctx, j.chat, r.Text)
				}
				if r.Restart {
					a.requestRestart()
				}
			}
		}
	}
}

// expire deletes messages after the ephemeral delay. If the process stops
// first, they are deleted at shutdown instead.
func (a *Adapter) expire(ctx context.Context, chat int64, ids []int64) {
	a.expiring.Go(func() {
		select {
		case <-time.After(a.cfg.EphemeralTTL):
		case <-ctx.Done():
		}
		// A fresh context: on shutdown the deletion must still go out.
		dctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, id := range ids {
			if !a.c.delete(dctx, chat, id) {
				a.cfg.Log.Warn("telegram could not delete a settings message")
			}
		}
	})
}

func (a *Adapter) ask(ctx context.Context, chat int64, text, approval string) {
	if err := a.c.sendButtons(ctx, chat, text, approval); err != nil && ctx.Err() == nil {
		a.cfg.Log.Warn("telegram send failed", "error", err.Error())
	}
}

func (a *Adapter) reply(ctx context.Context, chat int64, text string) {
	if err := a.c.send(ctx, chat, text); err != nil && ctx.Err() == nil {
		a.cfg.Log.Warn("telegram send failed", "error", err.Error())
	}
}
