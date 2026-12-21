package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"wavelet/internal/media"
)

// Voice notes are transcribed by a speech-to-text server: whisper.cpp's whisper-server (the "whisper" service in
// compose.yaml, which runs on this machine) or any OpenAI-compatible /v1/audio/transcriptions endpoint. New voice
// notes are transcribed as they arrive (TRANSCRIBE_AUTO); any voice note or audio file can be transcribed on request.

// noSpeech is stored when the server found nothing to transcribe, so the message isn't sent again.
const noSpeech = "(no speech)"

// transcriber talks to the speech-to-text server.
type transcriber struct {
	url      string // TRANSCRIBE_URL
	model    string // TRANSCRIBE_MODEL (OpenAI-compatible servers)
	apiKey   string // TRANSCRIBE_API_KEY (OpenAI-compatible servers)
	language string // TRANSCRIBE_LANGUAGE: "" or "auto" = detect
	client   *http.Client
}

func newTranscriber(url, model, apiKey, language string) *transcriber {
	if strings.TrimSpace(url) == "" {
		return nil
	}
	return &transcriber{url: strings.TrimSpace(url), model: model, apiKey: apiKey, language: strings.TrimSpace(language),
		client: &http.Client{Timeout: 15 * time.Minute}}
}

// openAI says whether the server speaks the OpenAI API (else whisper.cpp's /inference).
func (t *transcriber) openAI() bool { return strings.Contains(t.url, "/audio/transcriptions") }

// transcribe sends an audio file and returns its text.
func (t *transcriber) transcribe(ctx context.Context, path string) (string, error) {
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
		fields["model"] = first(t.model, "whisper-1")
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

var (
	errTranscribeOff = errors.New("transcription is off: set TRANSCRIBE_URL (see the README)")
	errNotAudio      = errors.New("this message is not a voice note or audio file")
)

// Transcribe returns a message's transcript, transcribing it first if it hasn't been. account and chat narrow the
// message down ("" = any).
func (c *Connector) Transcribe(ctx context.Context, account, chat, id string) (string, error) {
	m, err := c.store.GetMessage(ctx, accountName(account), chat, id)
	if err != nil {
		return "", err
	}
	if m == nil {
		return "", fmt.Errorf("message %s not found", id)
	}
	if m.Transcript != "" {
		return m.Transcript, nil
	}
	if m.MediaType != "audio" {
		return "", errNotAudio
	}
	if c.transcriber == nil {
		return "", errTranscribeOff
	}
	text, err, _ := c.transcriptions.Do(media.Key(m), func() (any, error) {
		if now, _ := c.store.GetMessage(ctx, m.Account, m.ChatJID, m.ID); now != nil && now.Transcript != "" {
			return now.Transcript, nil // done just before
		}
		return c.transcribeNow(ctx, m)
	})
	if err != nil {
		return "", err
	}
	return text.(string), nil
}

// transcribeNow downloads a voice note, transcribes it and stores the text.
func (c *Connector) transcribeNow(ctx context.Context, m *Message) (string, error) {
	rel, err := c.download(ctx, m.Account, m.ChatJID, m.ID)
	if err != nil {
		return "", fmt.Errorf("downloading the audio: %w", err)
	}
	text, err := c.transcriber.transcribe(ctx, c.media.Path(rel))
	if err != nil {
		return "", err
	}
	if text == "" {
		text = noSpeech
	}
	if err := c.store.SetTranscript(ctx, m.Account, m.ChatJID, m.ID, text); err != nil {
		return "", err
	}
	return text, nil
}

// transcribeJob is a voice note waiting to be transcribed.
type transcribeJob struct{ account, chat, id string }

// queueTranscription transcribes a new voice note in the background (one at a time, so the server isn't swamped).
func (c *Connector) queueTranscription(m *Message) {
	if c.transcriber == nil || !c.transcribeAuto || m.Kind != "voice" || c.transcribeQueue == nil {
		return
	}
	select {
	case c.transcribeQueue <- transcribeJob{m.Account, m.ChatJID, m.ID}:
	default:
		c.log.Warnf("Too many voice notes waiting to be transcribed: skipping %s (transcribe it later on request)", m.ID)
	}
}

// runTranscriptions works through the queue until ctx ends.
func (c *Connector) runTranscriptions(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-c.transcribeQueue:
			jctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
			text, err := c.Transcribe(jctx, j.account, j.chat, j.id)
			cancel()
			if err != nil {
				if ctx.Err() == nil {
					c.log.Warnf("Transcribing %s in %s failed: %v", j.id, j.chat, err)
				}
				continue
			}
			c.log.Infof("Transcribed voice note %s in %s (%d characters)", j.id, j.chat, len([]rune(text)))
		}
	}
}

// afterLive runs for each new live message: downloads media for AUTO_DOWNLOAD_CHATS and queues voice notes for
// transcription.
func (c *Connector) afterLive(m *Message, log func(string, ...any)) {
	if m.MediaType != "" && c.autoDownload[m.ChatJID] {
		go func() {
			if _, err := c.Download(context.Background(), m.Account, m.ChatJID, m.ID); err != nil {
				log("Auto-download of %s failed: %v", m.ID, err)
			}
		}()
	}
	c.queueTranscription(m)
}

// transcribeMode is how transcription is set up, for the settings.
func (c *Connector) transcribeMode() string {
	switch {
	case c.transcriber == nil:
		return "off"
	case c.transcribeAuto:
		return "auto"
	}
	return "on request"
}
