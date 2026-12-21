package main

import (
	"context"
	"errors"
	"fmt"
	"time"
	"wavelet/internal/media"
	"wavelet/internal/queue"
	"wavelet/internal/transcribe"
)

// Voice notes are transcribed by a speech-to-text server (see internal/transcribe): new ones as they arrive
// (TRANSCRIBE_AUTO), and any voice note or audio file on request. Media of AUTO_DOWNLOAD_CHATS is downloaded as it
// arrives. Both run in the background, a few at a time (see startWorkers).

var (
	errTranscribeOff = mark(errors.New("transcription is off: set TRANSCRIBE_URL (see the README)"), errOff)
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
		return "", mark(fmt.Errorf("message %s not found", id), errNotFound)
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
	text, err := c.transcriber.Transcribe(ctx, c.media.Path(rel))
	if err != nil {
		return "", err
	}
	if text == "" {
		text = transcribe.NoSpeech
	}
	if err := c.store.SetTranscript(ctx, m.Account, m.ChatJID, m.ID, text); err != nil {
		return "", err
	}
	return text, nil
}

// msgRef names a stored message.
type msgRef struct{ account, chat, id string }

// startWorkers starts the background work: transcribing new voice notes one at a time (so the server isn't swamped)
// and auto-downloads a few at a time. It stops when ctx ends; waitWorkers waits for that.
func (c *Connector) startWorkers(ctx context.Context) {
	if c.transcriber != nil && c.transcribeAuto {
		c.transcribeJobs = queue.New(500, func(ctx context.Context, j msgRef) {
			jctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
			defer cancel()
			text, err := c.Transcribe(jctx, j.account, j.chat, j.id)
			switch {
			case err != nil && ctx.Err() == nil:
				c.log.Warnf("Transcribing %s in %s failed: %v", j.id, j.chat, err)
			case err == nil:
				c.log.Infof("Transcribed voice note %s in %s (%d characters)", j.id, j.chat, len([]rune(text)))
			}
		})
		c.transcribeJobs.Start(ctx, 1)
	}
	// AUTO_DOWNLOAD_CHATS can change while running, so the downloaders run even while it is empty.
	c.downloadJobs = queue.New(1000, func(ctx context.Context, j msgRef) {
		jctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		if _, err := c.Download(jctx, j.account, j.chat, j.id); err != nil && ctx.Err() == nil {
			c.log.Warnf("Auto-download of %s in %s failed: %v", j.id, j.chat, err)
		}
	})
	c.downloadJobs.Start(ctx, 4)
}

func (c *Connector) waitWorkers() {
	c.transcribeJobs.Wait()
	c.downloadJobs.Wait()
}

// afterLive runs for each new live message: it queues the media of AUTO_DOWNLOAD_CHATS for download, and voice
// notes for transcription.
func (c *Connector) afterLive(m *Message) {
	ref := msgRef{m.Account, m.ChatJID, m.ID}
	if m.MediaType != "" && c.autoDownloads(m.ChatJID) && !c.downloadJobs.Add(ref) {
		c.log.Warnf("Too many downloads waiting: skipping %s (download it later on request)", m.ID)
	}
	if m.Kind == "voice" && c.transcribeJobs != nil && !c.transcribeJobs.Add(ref) {
		c.log.Warnf("Too many voice notes waiting to be transcribed: skipping %s (transcribe it later on request)", m.ID)
	}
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
