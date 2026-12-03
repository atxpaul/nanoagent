// Package telegram is a small long-polling adapter for the Telegram Bot API.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	DefaultAPI  = "https://api.telegram.org"
	maxBody     = 2 << 20
	pollSeconds = 30
	// Telegram counts message length in UTF-16 units; its limit is 4096.
	maxUnits = 4000
)

// client keeps the token out of every error: it is part of the request URL,
// which net/http includes in its errors.
type client struct {
	api, token string
	http       *http.Client
}

type apiError struct {
	Code       int
	RetryAfter time.Duration
}

func (e *apiError) Error() string { return fmt.Sprintf("telegram: api error %d", e.Code) }

var errTransport = errors.New("telegram: request failed")

type callback struct {
	ID   string `json:"id"`
	From struct {
		ID    int64 `json:"id"`
		IsBot bool  `json:"is_bot"`
	} `json:"from"`
	Message *struct {
		MessageID int64 `json:"message_id"`
		Chat      struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
	} `json:"message"`
	Data string `json:"data"`
}

type update struct {
	ID       int64     `json:"update_id"`
	Callback *callback `json:"callback_query"`
	Message  *struct {
		From *struct {
			ID    int64 `json:"id"`
			IsBot bool  `json:"is_bot"`
		} `json:"from"`
		Chat struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
		MessageID int64  `json:"message_id"`
		Text      string `json:"text"`
		ReplyTo   *struct {
			Text string `json:"text"`
		} `json:"reply_to_message"`
	} `json:"message"`
}

func (c *client) call(ctx context.Context, method string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.api+"/bot"+c.token+"/"+method, bytes.NewReader(b))
	if err != nil {
		return errTransport // the cause would contain the URL
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errTransport
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errTransport
	}
	var w struct {
		OK         bool            `json:"ok"`
		Code       int             `json:"error_code"`
		Result     json.RawMessage `json:"result"`
		Parameters struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if json.Unmarshal(data, &w) != nil {
		return &apiError{Code: resp.StatusCode}
	}
	if !w.OK {
		return &apiError{w.Code, time.Duration(w.Parameters.RetryAfter) * time.Second}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(w.Result, out); err != nil {
		return errTransport
	}
	return nil
}

func (c *client) updates(ctx context.Context, offset int64) ([]update, error) {
	return c.updatesWait(ctx, offset, pollSeconds)
}

// updatesWait polls for up to secs seconds. With zero it returns at once,
// which also confirms every update before offset.
func (c *client) updatesWait(ctx context.Context, offset int64, secs int) ([]update, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(secs+15)*time.Second)
	defer cancel()
	var u []update
	err := c.call(ctx, "getUpdates", map[string]any{
		"offset": offset, "timeout": secs, "allowed_updates": []string{"message", "callback_query"},
	}, &u)
	return u, err
}

func (c *client) send(ctx context.Context, chat int64, text string) error {
	return c.sendWith(ctx, chat, text, nil)
}

// sendButtons attaches Run and Cancel buttons to the last part of the text.
func (c *client) sendButtons(ctx context.Context, chat int64, text, approval string) error {
	return c.sendWith(ctx, chat, text, map[string]any{"inline_keyboard": [][]map[string]string{{
		{"text": "▶ Ejecutar / Run", "callback_data": "ok:" + approval},
		{"text": "✖ Cancelar / Cancel", "callback_data": "no:" + approval},
	}}})
}

func (c *client) sendWith(ctx context.Context, chat int64, text string, markup any) error {
	_, err := c.sendAll(ctx, chat, text, markup)
	return err
}

// sendIDs sends text and returns the IDs of the messages it took.
func (c *client) sendIDs(ctx context.Context, chat int64, text string) ([]int64, error) {
	return c.sendAll(ctx, chat, text, nil)
}

func (c *client) sendAll(ctx context.Context, chat int64, text string, markup any) ([]int64, error) {
	var ids []int64
	parts := split(text, maxUnits)
	for i, part := range parts {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		// Plain text: model output is never parsed as markup.
		body := map[string]any{"chat_id": chat, "text": part, "link_preview_options": map[string]bool{"is_disabled": true}}
		if markup != nil && i == len(parts)-1 {
			body["reply_markup"] = markup
		}
		var sent struct {
			MessageID int64 `json:"message_id"`
		}
		err := c.call(ctx, "sendMessage", body, &sent)
		cancel()
		if err != nil {
			return ids, err
		}
		ids = append(ids, sent.MessageID)
	}
	return ids, nil
}

func (c *client) answerCallback(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_ = c.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": id}, nil)
}

func (c *client) dropButtons(ctx context.Context, chat, message int64) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_ = c.call(ctx, "editMessageReplyMarkup", map[string]any{
		"chat_id": chat, "message_id": message, "reply_markup": map[string]any{"inline_keyboard": [][]any{}},
	}, nil)
}

// delete removes a message; in private chats a bot may delete incoming
// messages for up to 48 hours.
func (c *client) delete(ctx context.Context, chat, message int64) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.call(ctx, "deleteMessage", map[string]any{"chat_id": chat, "message_id": message}, nil) == nil
}

func (c *client) typing(ctx context.Context, chat int64) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_ = c.call(ctx, "sendChatAction", map[string]any{"chat_id": chat, "action": "typing"}, nil)
}

// split cuts text into parts of at most limit UTF-16 units, preferring line
// breaks and never breaking a rune.
func split(text string, limit int) []string {
	var out []string
	text = strings.TrimSpace(text)
	for text != "" {
		units, end := 0, len(text)
		for i, r := range text {
			units += utf16.RuneLen(r)
			if units > limit {
				end = i
				break
			}
		}
		if end < len(text) {
			if nl := strings.LastIndexByte(text[:end], '\n'); nl > end/2 {
				end = nl
			}
		}
		if p := strings.TrimSpace(text[:end]); p != "" {
			out = append(out, p)
		}
		text = strings.TrimSpace(text[end:])
	}
	return out
}
