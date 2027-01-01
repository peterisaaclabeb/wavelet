package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// WhatsApp deletes media from its servers after some weeks, but the phone usually still has it. As WhatsApp's own
// linked devices do, Wavelet then asks the phone to upload the file again: it sends a "media retry" receipt, and
// the phone answers with the path of the new upload (an events.MediaRetry).

// reuploadWait is how long to wait for the phone's answer. It is short because callers download several files in turn.
const reuploadWait = 20 * time.Second

// isMediaGone tells whether a download failed because WhatsApp's servers no longer serve the file.
func isMediaGone(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) || errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

// fetchOrReupload downloads media to f. If WhatsApp no longer has it, reupload asks the phone for it and returns the
// new path, which is then downloaded.
func fetchOrReupload(media whatsmeow.DownloadableMessage, f *os.File,
	download func(whatsmeow.DownloadableMessage, *os.File) error, reupload func(mediaKey []byte) (string, error)) error {
	err := download(media, f)
	if !isMediaGone(err) || len(media.GetMediaKey()) == 0 {
		return describeDownloadError(err)
	}
	path, rerr := reupload(media.GetMediaKey())
	if rerr != nil {
		return fmt.Errorf("%w; %w", describeDownloadError(err), rerr)
	}
	if err := setDirectPath(media, path); err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return describeDownloadError(download(media, f))
}

// setDirectPath points media (an image, video, audio, document or sticker message) at another upload of its file.
func setDirectPath(media whatsmeow.DownloadableMessage, path string) error {
	pm, ok := media.(proto.Message)
	if !ok {
		return fmt.Errorf("can't change the path of a %T", media)
	}
	r := pm.ProtoReflect()
	fd := r.Descriptor().Fields().ByName("directPath")
	if fd == nil {
		return fmt.Errorf("a %T has no path", media)
	}
	r.Set(fd, protoreflect.ValueOfString(path))
	return nil
}

// reupload asks the phone to upload m's media again with send, waits for its answer and returns the new path.
func (a *waAccount) reupload(ctx context.Context, m *Message, mediaKey []byte, wait time.Duration,
	send func(context.Context, *types.MessageInfo, []byte) error) (string, error) {
	info, err := messageInfo(m)
	if err != nil {
		return "", err
	}
	answer := make(chan *events.MediaRetry, 1)
	a.reuploads.Store(m.ID, answer) // downloads of one message are never concurrent (see Connector.download)
	defer a.reuploads.Delete(m.ID)
	if err := send(ctx, info, mediaKey); err != nil {
		return "", fmt.Errorf("asking the phone to upload it again failed: %w", err)
	}
	a.log.Infof("Asked the phone to upload the media of %s again", m.ID)
	timeout := time.NewTimer(wait)
	defer timeout.Stop()
	select {
	case e := <-answer:
		return reuploadedPath(e, mediaKey)
	case <-timeout.C:
		return "", fmt.Errorf("the phone was asked to upload it again but didn't answer within %s: open WhatsApp on it and try again", wait)
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// reuploadAnswered hands the phone's answer to the download waiting for it, if one still is.
func (a *waAccount) reuploadAnswered(e *events.MediaRetry) {
	if ch, ok := a.reuploads.Load(e.MessageID); ok {
		select {
		case ch.(chan *events.MediaRetry) <- e:
		default: // answered already
		}
	}
}

// reuploadedPath reads the phone's answer: the path of the new upload, or why there is none.
func reuploadedPath(e *events.MediaRetry, mediaKey []byte) (string, error) {
	const notOnPhone = "the phone no longer has it either"
	n, err := whatsmeow.DecryptMediaRetryNotification(e, mediaKey)
	switch {
	case errors.Is(err, whatsmeow.ErrMediaNotAvailableOnPhone):
		return "", errors.New(notOnPhone)
	case err != nil:
		return "", fmt.Errorf("the phone couldn't upload it again: %w", err)
	case n.GetResult() == waMmsRetry.MediaRetryNotification_NOT_FOUND:
		return "", errors.New(notOnPhone)
	case n.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || n.GetDirectPath() == "":
		return "", fmt.Errorf("the phone couldn't upload it again (%s)", n.GetResult())
	}
	return n.GetDirectPath(), nil
}

// messageInfo is what whatsmeow needs to name a stored message to the phone.
func messageInfo(m *Message) (*types.MessageInfo, error) {
	chat, err := types.ParseJID(m.ChatJID)
	if err != nil {
		return nil, err
	}
	info := &types.MessageInfo{ID: m.ID, Timestamp: m.Timestamp,
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: m.FromMe, IsGroup: chat.Server == types.GroupServer}}
	if info.IsGroup {
		if info.Sender, err = types.ParseJID(m.Sender); err != nil {
			return nil, err
		}
	}
	return info, nil
}
