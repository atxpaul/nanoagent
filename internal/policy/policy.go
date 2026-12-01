// Package policy decides who may talk to the agent and which tools they may
// use. Everything is denied unless listed.
package policy

// Identity is an authenticated caller. Its zero value has no permissions.
type Identity struct {
	Channel string
	User    string
	Chat    string
}

type Policy struct {
	channels map[string]bool
	tools    map[string]bool
}

func New(channels, tools []string) *Policy {
	p := &Policy{channels: map[string]bool{}, tools: map[string]bool{}}
	for _, c := range channels {
		p.channels[c] = true
	}
	for _, t := range tools {
		p.tools[t] = true
	}
	return p
}

func (p *Policy) AllowTool(id Identity, tool string) bool {
	return id.User != "" && p.channels[id.Channel] && p.tools[tool]
}

// Telegram is the allowlist for Telegram updates. Both the sender and the chat
// must be listed, and only private chats are accepted.
type Telegram struct {
	users, chats map[int64]bool
}

func NewTelegram(users, chats []int64) *Telegram {
	t := &Telegram{users: map[int64]bool{}, chats: map[int64]bool{}}
	for _, u := range users {
		t.users[u] = true
	}
	for _, c := range chats {
		t.chats[c] = true
	}
	return t
}

func (t *Telegram) Allow(user, chat int64, chatType string) bool {
	return chatType == "private" && t.users[user] && t.chats[chat]
}
