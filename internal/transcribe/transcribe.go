// Package transcribe turns voice notes into text with a speech-to-text server: whisper.cpp's whisper-server (the
// "whisper" service in compose.yaml, which runs on this machine) or any OpenAI-compatible /v1/audio/transcriptions
// endpoint.
package transcribe

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"wavelet/internal/config"
)

// NoSpeech is the text of a recording the server found nothing to transcribe in.
const NoSpeech = "(no speech)"

// Client talks to the speech-to-text server.
type Client struct {
	url      string // TRANSCRIBE_URL
	model    string // TRANSCRIBE_MODEL (OpenAI-compatible servers)
	apiKey   string // TRANSCRIBE_API_KEY (OpenAI-compatible servers)
	language string // TRANSCRIBE_LANGUAGE: "" or "auto" = detect
	client   *http.Client
}

// New is a client for the server in cfg, or nil when transcription is off (no URL).
func New(cfg config.Transcribe) *Client {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil
	}
	return &Client{url: strings.TrimSpace(cfg.URL), model: cfg.Model, apiKey: cfg.APIKey, language: strings.TrimSpace(cfg.Language),
		client: &http.Client{Timeout: 15 * time.Minute}}
}

// URL is the server's address.
func (t *Client) URL() string { return t.url }

// openAI says whether the server speaks the OpenAI API (else whisper.cpp's /inference).
func (t *Client) openAI() bool { return strings.Contains(t.url, "/audio/transcriptions") }

// Transcribe sends an audio file and returns its text ("" when there is no speech).
func (t *Client) Transcribe(ctx context.Context, path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("file", filepath.Base(path))
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, f); err != nil {
		return "", err
	}
	fields := map[string]string{"response_format": "json", "temperature": "0"}
	if t.openAI() {
		fields["model"] = cmp.Or(t.model, "whisper-1")
	}
	if t.language != "" && t.language != "auto" {
		fields["language"] = t.language
	}
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			return "", err
		}
	}
	if err := w.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, &body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	if t.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.apiKey)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("the transcription server didn't answer (is it running? TRANSCRIBE_URL=%s): %w", t.url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var out struct {
		Text  string `json:"text"`
		Error any    `json:"error"`
	}
	_ = json.Unmarshal(data, &out)
	if resp.StatusCode != http.StatusOK || out.Error != nil {
		msg := strings.TrimSpace(string(data))
		if out.Error != nil {
			b, _ := json.Marshal(out.Error)
			msg = string(b)
		}
		return "", fmt.Errorf("the transcription server said %s: %s", resp.Status, short(msg))
	}
	return strings.TrimSpace(out.Text), nil
}

// short is the start of a long server answer, on one line.
func short(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if r := []rune(s); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}
