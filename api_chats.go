package main

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// chatRoutes are the routes for one chat or message, and the settings that can change while running.
func chatRoutes(mux *http.ServeMux, c *Connector) {
	// ----- settings -----
	// Body: {"read_only": true, "auto_download_chats": [...]} (either or both): replaces those settings until reset.
	mux.HandleFunc("PATCH /api/settings", func(w http.ResponseWriter, r *http.Request) {
		var ch SettingsChange
		if !readJSON(w, r, &ch) {
			return
		}
		s, err := c.ChangeSettings(r.Context(), ch)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, s)
	})
	mux.HandleFunc("POST /api/settings/reset", func(w http.ResponseWriter, r *http.Request) {
		s, err := c.ResetSettings(r.Context())
		reply(w, s, err)
	})

	// ----- one chat -----
	mux.HandleFunc("GET /api/chats/{chat}", func(w http.ResponseWriter, r *http.Request) {
		ch, err := c.Chat(r.Context(), r.URL.Query().Get("account"), r.PathValue("chat"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, ch)
	})
	// The chat's messages, with /api/messages' parameters (limit, order, after, before, q).
	mux.HandleFunc("GET /api/chats/{chat}/messages", func(w http.ResponseWriter, r *http.Request) {
		ch, err := c.Chat(r.Context(), r.URL.Query().Get("account"), r.PathValue("chat"))
		if err != nil {
			writeError(w, err)
			return
		}
		q := r.URL.Query()
		q.Set("account", ch.Account)
		q.Set("chat", ch.JID)
		listMessages(w, r, c, q)
	})
	// Every stored message of the chat, oldest first: ?format=json (default: {"chat": …, "messages": […]}),
	// jsonl (the chat, then one message per line) or text (one line per message, for reading).
	mux.HandleFunc("GET /api/chats/{chat}/export", func(w http.ResponseWriter, r *http.Request) {
		exportChat(w, r, c)
	})
	// Body: {"count": 50, "account": "..."}: fetches messages older than the oldest one stored. Telegram answers at
	// once; WhatsApp asks the phone (up to 50 at a time), and the messages arrive a little later.
	mux.HandleFunc("POST /api/chats/{chat}/history", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Account string `json:"account"`
			Count   int    `json:"count"`
		}
		if !readJSON(w, r, &b) {
			return
		}
		res, err := c.FetchOlder(r.Context(), b.Account, r.PathValue("chat"), b.Count)
		if err != nil {
			writeError(w, err)
			return
		}
		code := 200
		if res.Requested > 0 {
			code = http.StatusAccepted
		}
		writeJSON(w, code, res)
	})

	// ----- one message -----
	mux.HandleFunc("GET /api/messages/{chat}/{id}", func(w http.ResponseWriter, r *http.Request) {
		m, err := c.Message(r.Context(), r.URL.Query().Get("account"), r.PathValue("chat"), r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, 200, m)
	})
	// The media file itself (downloaded first if it isn't yet). ?download=1 asks the browser to save it.
	mux.HandleFunc("GET /api/messages/{chat}/{id}/media", func(w http.ResponseWriter, r *http.Request) {
		path, m, err := c.MediaFile(r.Context(), r.URL.Query().Get("account"), r.PathValue("chat"), r.PathValue("id"))
		if err != nil {
			writeError(w, err)
			return
		}
		f, err := os.Open(path)
		if err != nil {
			writeError(w, mark(fmt.Errorf("the downloaded file is gone: %w", err), errNotFound))
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		name := m.FileName
		if name == "" {
			name = filepath.Base(path)
		}
		disposition := "inline"
		if r.URL.Query().Get("download") != "" {
			disposition = "attachment"
		}
		if m.Mimetype != "" {
			w.Header().Set("Content-Type", m.Mimetype)
		}
		w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(w, r, name, info.ModTime(), f)
	})
}

// listMessages answers a message list for the query parameters q.
func listMessages(w http.ResponseWriter, r *http.Request, c *Connector, q map[string][]string) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	mq := MessageQuery{Account: accountName(get("account")), Network: get("network"), Chat: get("chat"), Search: get("q"),
		Newest: get("order") == "newest"}
	mq.Limit, _ = strconv.Atoi(get("limit"))
	var err error
	if mq.After, err = parseTime(get("after")); err == nil {
		mq.Before, err = parseTime(get("before"))
	}
	if err != nil {
		writeError(w, err)
		return
	}
	msgs, err := c.store.ListMessages(r.Context(), mq)
	reply(w, msgs, err)
}

// exportFormats are the formats of a chat export: file extension and content type.
var exportFormats = map[string]struct{ ext, ctype string }{
	"json":  {".json", "application/json; charset=utf-8"},
	"jsonl": {".jsonl", "application/x-ndjson; charset=utf-8"},
	"text":  {".txt", "text/plain; charset=utf-8"},
}

func exportChat(w http.ResponseWriter, r *http.Request, c *Connector) {
	format := r.URL.Query().Get("format")
	if format == "" {
		format = "json"
	}
	f, ok := exportFormats[format]
	if !ok {
		writeError(w, fmt.Errorf("unknown format %q (json, jsonl or text)", format))
		return
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	n := 0
	start := func(ch *Chat) error {
		w.Header().Set("Content-Type", f.ctype)
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment",
			map[string]string{"filename": "wavelet " + strings.NewReplacer(":", "_", "@", "_").Replace(ch.JID) + f.ext}))
		switch format {
		case "json":
			fmt.Fprint(w, `{"chat":`)
			if err := enc.Encode(ch); err != nil {
				return err
			}
			fmt.Fprint(w, `,"messages":[`)
		case "jsonl":
			return enc.Encode(ch)
		case "text":
			name := ch.Name
			if name == "" {
				name = ch.JID
			}
			_, err := fmt.Fprintf(w, "%s (%s, %s account %s)\n\n", name, ch.JID, networkLabel(ch.Network), ch.Account)
			return err
		}
		return nil
	}
	err := c.ExportChat(r.Context(), r.URL.Query().Get("account"), r.PathValue("chat"), start, func(m Message) error {
		n++
		switch format {
		case "json":
			if n > 1 {
				fmt.Fprint(w, ",")
			}
			return enc.Encode(m)
		case "jsonl":
			return enc.Encode(m)
		}
		_, err := fmt.Fprintln(w, textLine(m))
		return err
	})
	if err != nil {
		if n == 0 && w.Header().Get("Content-Disposition") == "" {
			writeError(w, err) // nothing sent yet
		}
		return // the answer is cut short; the client sees it end early
	}
	if format == "json" {
		fmt.Fprintln(w, "]}")
	}
}

// textLine is a message as one line of a text export: "[2026-12-21 09:00] Name: text".
func textLine(m Message) string {
	who := m.SenderName
	switch {
	case m.FromMe:
		who = "me"
	case who == "":
		who = m.Sender
	}
	text := m.Text
	if m.MediaType != "" {
		media := "<" + m.Kind
		if m.FileName != "" {
			media += " " + m.FileName
		}
		media += ">"
		text = strings.TrimSpace(media + " " + text)
	}
	if m.Transcript != "" {
		text += " [transcript: " + m.Transcript + "]"
	}
	if m.Deleted {
		text += " (deleted)"
	}
	return fmt.Sprintf("[%s] %s: %s", m.Timestamp.Local().Format("2006-01-02 15:04"), who, strings.ReplaceAll(text, "\n", "\n    "))
}
