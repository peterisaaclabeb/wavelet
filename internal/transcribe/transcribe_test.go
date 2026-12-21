package transcribe

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"wavelet/internal/config"
)

// fakeWhisper answers like whisper.cpp's /inference (or the OpenAI API) and records the form it was sent.
type fakeWhisper struct {
	mu    sync.Mutex
	calls []map[string]string // form fields, plus "file" (its content), "filename" and "auth"
	reply string
	code  int
}

func (f *fakeWhisper) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	call := map[string]string{"auth": r.Header.Get("Authorization")}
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
	w.WriteHeader(cmp.Or(code, 200))
	_, _ = io.WriteString(w, reply)
}

func TestClient(t *testing.T) {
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
	tr := New(config.Transcribe{URL: srv.URL + "/inference", Language: "auto"})
	text, err := tr.Transcribe(ctx, path)
	if err != nil || text != "hello there" {
		t.Fatalf("got %q, %v", text, err)
	}
	c := f.calls[0]
	if c["file"] != "OggS…" || c["filename"] != "note.ogg" || c["response_format"] != "json" || c["model"] != "" ||
		c["language"] != "" || c["auth"] != "" {
		t.Fatalf("whisper.cpp request: %v", c)
	}

	// OpenAI-compatible: model (default whisper-1), language and the key.
	tr = New(config.Transcribe{URL: srv.URL + "/v1/audio/transcriptions", APIKey: "sk-test", Language: "ar"})
	if _, err := tr.Transcribe(ctx, path); err != nil {
		t.Fatal(err)
	}
	c = f.calls[1]
	if c["model"] != "whisper-1" || c["language"] != "ar" || c["auth"] != "Bearer sk-test" {
		t.Fatalf("OpenAI request: %v", c)
	}

	// Errors are reported, with what the server said.
	f.reply, f.code = `{"error": "failed to read audio"}`, 500
	if _, err := tr.Transcribe(ctx, path); err == nil || !strings.Contains(err.Error(), "failed to read audio") {
		t.Fatalf("error: %v", err)
	}
	if New(config.Transcribe{URL: "  "}) != nil {
		t.Fatal("an empty TRANSCRIBE_URL should turn transcription off")
	}
}
