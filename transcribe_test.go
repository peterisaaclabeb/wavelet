package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// fakeWhisper answers like whisper.cpp's /inference (or the OpenAI API) and records what it was sent.
type fakeWhisper struct {
	mu    sync.Mutex
	calls []map[string]string // form fields, plus "file" (its content) and "auth"
	reply string              // the JSON body to answer with
	code  int
}

func (f *fakeWhisper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	call := map[string]string{"path": r.URL.Path, "auth": r.Header.Get("Authorization")}
	for k, v := range r.MultipartForm.Value {
		call[k] = v[0]
	}
	if fh := r.MultipartForm.File["file"]; len(fh) == 1 {
		file, _ := fh[0].Open()
		data, _ := io.ReadAll(file)
		call["file"], call["filename"] = string(data), fh[0].Filename
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	reply, code := f.reply, f.code
	f.mu.Unlock()
	if code == 0 {
		code = 200
	}
	w.WriteHeader(code)
	_, _ = io.WriteString(w, reply)
}

func (f *fakeWhisper) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func TestTranscriber(t *testing.T) {
	f := &fakeWhisper{reply: `{"text": "  hello there \n"}`}
	srv := httptest.NewServer(f)
	defer srv.Close()
	dir := t.TempDir()
	path := dir + "/note.ogg"
	if err := os.WriteFile(path, []byte("OggS…"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// whisper.cpp: the file and response_format; no model; language only when set.
	tr := newTranscriber(srv.URL+"/inference", "", "", "auto")
	text, err := tr.transcribe(ctx, path)
	if err != nil || text != "hello there" {
		t.Fatalf("got %q, %v", text, err)
	}
	c := f.calls[0]
	if c["file"] != "OggS…" || c["filename"] != "note.ogg" || c["response_format"] != "json" || c["model"] != "" ||
		c["language"] != "" || c["auth"] != "" {
		t.Fatalf("whisper.cpp request: %v", c)
	}

	// OpenAI-compatible: model (default whisper-1), language and the key.
	tr = newTranscriber(srv.URL+"/v1/audio/transcriptions", "", "sk-test", "ar")
	if _, err := tr.transcribe(ctx, path); err != nil {
		t.Fatal(err)
	}
	c = f.calls[1]
	if c["model"] != "whisper-1" || c["language"] != "ar" || c["auth"] != "Bearer sk-test" {
		t.Fatalf("OpenAI request: %v", c)
	}

	// Errors are reported, with what the server said.
	f.reply, f.code = `{"error": "failed to read audio"}`, 500
	if _, err := tr.transcribe(ctx, path); err == nil || !strings.Contains(err.Error(), "failed to read audio") {
		t.Fatalf("error: %v", err)
	}
	if newTranscriber("  ", "", "", "") != nil {
		t.Fatal("an empty TRANSCRIBE_URL should turn transcription off")
	}
}

// A new voice note is transcribed as it arrives; audio files and history wait to be asked; asking again returns the
// stored text; search finds transcripts.
func TestTranscribeVoiceNotes(t *testing.T) {
	f := &fakeWhisper{reply: `{"text": "the delivery comes on Tuesday"}`}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := newTestConnector(t)
	c.transcriber = newTranscriber(srv.URL+"/inference", "", "", "")
	c.transcribeAuto = true
	c.transcribeQueue = make(chan transcribeJob, 10)
	c.log = waLog.Noop
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.runTranscriptions(ctx)

	a := linkedTG(t, c)
	a.connected.Store(true)
	a.testDownload = func(ctx context.Context, loc tg.InputFileLocationClass, w io.Writer) error {
		_, err := w.Write([]byte("OggS"))
		return err
	}
	audio := func(id int, voice bool) *tg.Message {
		return &tg.Message{ID: id, PeerID: &tg.PeerUser{UserID: 100}, Date: 1_766_000_000,
			Media: &tg.MessageMediaDocument{Document: &tg.Document{ID: int64(id), MimeType: "audio/ogg", Size: 4,
				Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeAudio{Voice: voice}}}}}
	}
	if err := a.tgUpdateHandler().Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewMessage{Message: audio(1, true)}, &tg.UpdateNewMessage{Message: audio(2, false)}}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for tgMsg(t, c, "tg:100", "1").Transcript == "" {
		if time.Now().After(deadline) {
			t.Fatal("the voice note wasn't transcribed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if m := tgMsg(t, c, "tg:100", "1"); m.Kind != "voice" || m.Transcript != "the delivery comes on Tuesday" {
		t.Fatalf("voice note: %+v", m)
	}
	if f.calls[0]["file"] != "OggS" {
		t.Fatalf("sent %q", f.calls[0]["file"])
	}
	time.Sleep(50 * time.Millisecond)
	if tgMsg(t, c, "tg:100", "2").Transcript != "" || f.n() != 1 {
		t.Fatal("an audio file was transcribed without being asked")
	}

	// On request: the audio file is transcribed, the voice note's stored text is returned without asking the server.
	if text, err := c.Transcribe(ctx, a.Name(), "tg:100", "2"); err != nil || text != "the delivery comes on Tuesday" {
		t.Fatalf("on request: %q, %v", text, err)
	}
	if text, err := c.Transcribe(ctx, "", "tg:100", "1"); err != nil || text == "" || f.n() != 2 {
		t.Fatalf("stored: %q, %v, %d calls", text, err, f.n())
	}
	if msgs, _ := c.store.ListMessages(ctx, MessageQuery{Search: "tuesday"}); len(msgs) != 2 {
		t.Fatalf("search found %d", len(msgs))
	}

	// Silence is stored as such (not sent again); text messages and transcription turned off are refused.
	f.reply = `{"text": ""}`
	if err := a.tgUpdateHandler().Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{
		&tg.UpdateNewMessage{Message: &tg.Message{ID: 3, PeerID: &tg.PeerUser{UserID: 100}, Date: 1_766_000_000, Message: "hi"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Transcribe(ctx, "", "tg:100", "3"); err != errNotAudio {
		t.Fatalf("text message: %v", err)
	}
	_ = c.store.SetTranscript(ctx, a.Name(), "tg:100", "2", "")
	if text, _ := c.Transcribe(ctx, "", "tg:100", "2"); text != noSpeech {
		t.Fatalf("silence: %q", text)
	}
	_ = c.store.SetTranscript(ctx, a.Name(), "tg:100", "2", "")
	c.transcriber = nil
	if _, err := c.Transcribe(ctx, "", "tg:100", "2"); err != errTranscribeOff {
		t.Fatalf("off: %v", err)
	}
}
