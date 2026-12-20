package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestParseContent(t *testing.T) {
	cases := []struct {
		name      string
		msg       *waE2E.Message
		kind      string
		text      string
		hasMedia  bool
		forwarded bool
	}{
		{"text", &waE2E.Message{Conversation: proto.String("hi")}, "text", "hi", false, false},
		{"extended", &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("link"),
			ContextInfo: &waE2E.ContextInfo{IsForwarded: proto.Bool(true)}}}, "text", "link", false, true},
		{"image caption", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("size L, 500"),
			Mimetype: proto.String("image/jpeg")}}, "image", "size L, 500", true, false},
		{"document with caption", &waE2E.Message{DocumentWithCaptionMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
			DocumentMessage: &waE2E.DocumentMessage{Caption: proto.String("invoice"), FileName: proto.String("a.pdf")}}}},
			"document", "invoice", true, false},
		{"ephemeral image", &waE2E.Message{EphemeralMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{
			ImageMessage: &waE2E.ImageMessage{Caption: proto.String("x")}}}}, "image", "x", true, false},
		{"album", &waE2E.Message{AlbumMessage: &waE2E.AlbumMessage{ExpectedImageCount: proto.Uint32(4)}}, "album",
			"[album: 4 photos, 0 videos]", false, false},
		{"reaction is skipped", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("❤")}}, "", "", false, false},
		{"key distribution only is skipped", &waE2E.Message{SenderKeyDistributionMessage: &waE2E.SenderKeyDistributionMessage{}}, "", "", false, false},
		{"unknown kind is kept", &waE2E.Message{EventMessage: &waE2E.EventMessage{Name: proto.String("party")}}, "other:eventMessage", "", false, false},
		{"nil", nil, "", "", false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := parseContent(c.msg)
			if p.kind != c.kind || p.text != c.text || (p.media != nil) != c.hasMedia || p.ctxInfo.GetIsForwarded() != c.forwarded {
				t.Fatalf("got kind=%q text=%q media=%v fwd=%v", p.kind, p.text, p.media != nil, p.ctxInfo.GetIsForwarded())
			}
		})
	}
}

func TestHelpers(t *testing.T) {
	for in, want := range map[[3]string]string{
		{"image/jpeg", "", "image"}:                ".jpg",
		{"audio/ogg; codecs=opus", "", "audio"}:    ".ogg",
		{"application/pdf", "Invoice.PDF", "doc"}:  ".PDF",
		{"", "", "sticker"}:                        ".webp",
		{"application/x-unknown-thing", "", "doc"}: "",
	} {
		if got := extFor(in[0], in[1], in[2]); got != want {
			t.Errorf("extFor%v = %q, want %q", in, got, want)
		}
	}
	if got := safe(`a/b\c:d*e?f"g<h>i|j`); strings.ContainsAny(got, `/\:*?"<>|`) {
		t.Errorf("safe left unsafe characters: %q", got)
	}
	for in, want := range map[string]string{
		"+20 100":                 "20100@s.whatsapp.net",
		"201001234567":            "201001234567@s.whatsapp.net",
		"120363000000000000@g.us": "120363000000000000@g.us",
	} {
		in2 := strings.ReplaceAll(in, " ", "")
		j, err := parseRecipient(in2)
		if err != nil || j.String() != want {
			t.Errorf("parseRecipient(%q) = %v, %v; want %s", in2, j, err, want)
		}
	}
	if _, err := parseRecipient(""); err == nil {
		t.Error("empty recipient accepted")
	}
	win := &Connector{hostMediaDir: `C:\data\media\`}
	if got := win.hostPath("123@g.us/A.jpg"); got != `C:\data\media\123@g.us\A.jpg` {
		t.Errorf("windows hostPath = %q", got)
	}
	nix := &Connector{hostMediaDir: "/srv/media/"}
	if got := nix.hostPath("123@g.us/A.jpg"); got != "/srv/media/123@g.us/A.jpg" {
		t.Errorf("unix hostPath = %q", got)
	}
	for _, s := range []string{"2026-12-17T20:25:00+02:00", "2026-12-17 20:25:00+02:00", "2026-12-17"} {
		if tm, err := parseTime(s); err != nil || tm == nil {
			t.Errorf("parseTime(%q): %v", s, err)
		}
	}
	if _, err := parseTime("yesterday"); err == nil {
		t.Error("parseTime accepted junk")
	}
}

// newTestConnector builds a connector on a temp SQLite database with an unlinked, unconnected WhatsApp client.
func newTestConnector(t *testing.T) *Connector {
	t.Helper()
	db, dialect, err := OpenDatabase("sqlite://" + filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	st := &Store{db: db, sqlite: true}
	if err := st.Init(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	container := sqlstore.NewWithDB(db, dialect, nil)
	if err := container.Upgrade(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := &Connector{offline: true, container: container, store: st, mediaDir: t.TempDir(),
		sendAllow: set("120363000000000000@g.us"), autoDownload: map[string]bool{}}
	c.addWhatsApp(container.NewDevice(), newAccountKey)
	return c
}

func seed(t *testing.T, c *Connector) {
	t.Helper()
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 20, 24, 0, 0, time.UTC)
	raw, _ := proto.Marshal(&waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("size L, 500")},
		MessageContextInfo: &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
			ParentMessageKey: &waCommon.MessageKey{ID: proto.String("ALBUM1")}}}})
	msgs := []*Message{
		{Account: "201000000001", ChatJID: "120363000000000000@g.us", ID: "M1", Timestamp: t0, Kind: "image", Text: "size L, 500", MediaType: "image", AlbumParent: "ALBUM1", Raw: raw},
		{Account: "201000000001", ChatJID: "120363000000000000@g.us", ID: "M2", Timestamp: t0.Add(time.Minute), Kind: "text", Text: "cost 335"},
	}
	for _, m := range msgs {
		if err := c.store.SaveMessage(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.store.UpsertChat(ctx, "201000000001", "120363000000000000@g.us", "Suppliers", true, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestSendIsLocked(t *testing.T) {
	c := newTestConnector(t)
	if _, err := c.Send(context.Background(), "", "201001234567", "hi"); !errors.Is(err, errNotAllowed) {
		t.Fatalf("send to an unlisted chat: %v", err)
	}
	// An allowed chat gets past the lock, then stops because this test client isn't connected.
	if _, err := c.Send(context.Background(), "", "120363000000000000@g.us", "hi"); err == nil || errors.Is(err, errNotAllowed) {
		t.Fatalf("send to an allowed chat: %v", err)
	}
	if _, err := c.Send(context.Background(), "", "120363000000000000@g.us", "  "); err == nil {
		t.Fatal("empty message accepted")
	}
}

func TestHTTPAPI(t *testing.T) {
	c := newTestConnector(t)
	seed(t, c)
	srv := httptest.NewServer(routes(c))
	defer srv.Close()

	get := func(path string, v any) int {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if v != nil {
			_ = json.NewDecoder(resp.Body).Decode(v)
		}
		return resp.StatusCode
	}
	post := func(path, body string, v any) int {
		resp, err := http.Post(srv.URL+path, "application/json", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_ = json.NewDecoder(resp.Body).Decode(v)
		return resp.StatusCode
	}

	var st Status
	if code := get("/api/status", &st); code != 200 || st.Linked || st.SendAllow != 1 {
		t.Fatalf("status %d %+v", code, st)
	}
	var chats []Chat
	if get("/api/chats?q=supp", &chats); len(chats) != 1 || chats[0].Name != "Suppliers" {
		t.Fatalf("chats %+v", chats)
	}
	var msgs []Message
	if get("/api/messages?chat=120363000000000000@g.us&after=2026-12-17T20:00:00Z", &msgs); len(msgs) != 2 || msgs[0].AlbumParent != "ALBUM1" {
		t.Fatalf("messages %+v", msgs)
	}
	if get("/api/messages?q=cost&order=newest", &msgs); len(msgs) != 1 || msgs[0].ID != "M2" {
		t.Fatalf("search %+v", msgs)
	}
	if code := get("/api/messages?after=yesterday", nil); code != 400 {
		t.Fatalf("bad time accepted: %d", code)
	}
	var r map[string]any
	if code := post("/api/send", `{"to":"201001234567","text":"x"}`, &r); code != 400 || r["success"] != false {
		t.Fatalf("send to unlisted chat: %d %v", code, r)
	}
	if code := post("/api/send", `{"recipient":"201001234567","message":"x"}`, &r); code != 400 {
		t.Fatalf("old field names: %d %v", code, r)
	}
	if code := post("/api/download", `{"chat":"120363000000000000@g.us","id":"M2"}`, &r); code != 400 || !strings.Contains(r["error"].(string), "no downloadable media") {
		t.Fatalf("download of a text message: %d %v", code, r)
	}
	if code := post("/api/download", `{"chat_jid":"x","message_id":"nope"}`, &r); code != 400 || !strings.Contains(r["error"].(string), "not found") {
		t.Fatalf("download of a missing message: %d %v", code, r)
	}
	if code := post("/api/send", `not json`, &r); code != 400 {
		t.Fatalf("bad JSON accepted: %d", code)
	}
}

func TestMCP(t *testing.T) {
	c := newTestConnector(t)
	seed(t, c)
	srv := httptest.NewServer(routes(c))
	defer srv.Close()

	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tl := range tools.Tools {
		names[tl.Name] = true
	}
	for _, n := range []string{"status", "list_chats", "list_messages", "download_media", "send_message"} {
		if !names[n] {
			t.Errorf("tool %s missing", n)
		}
	}

	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_messages",
		Arguments: map[string]any{"chat": "120363000000000000@g.us", "query": "size"}})
	if err != nil || res.IsError {
		t.Fatalf("list_messages: %v %+v", err, res)
	}
	b, _ := json.Marshal(res.StructuredContent)
	var out ListMessagesOut
	if err := json.Unmarshal(b, &out); err != nil || len(out.Messages) != 1 || out.Messages[0].Text != "size L, 500" {
		t.Fatalf("list_messages output: %s", b)
	}

	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "send_message",
		Arguments: map[string]any{"to": "201001234567", "text": "hi"}})
	if err != nil || !res.IsError {
		t.Fatalf("send_message to an unlisted chat should fail: %v %+v", err, res)
	}

	res, err = session.CallTool(ctx, &mcp.CallToolParams{Name: "download_media",
		Arguments: map[string]any{"ids": []string{"M2", "nope"}}})
	if err != nil || res.IsError {
		t.Fatalf("download_media: %v %+v", err, res)
	}
	b, _ = json.Marshal(res.StructuredContent)
	var dl DownloadOut
	if err := json.Unmarshal(b, &dl); err != nil || len(dl.Files) != 2 || dl.Files[0].Error == "" || dl.Files[1].Error == "" {
		t.Fatalf("download_media output: %s", b)
	}
}

// After a logout the old device can't be used again; linking must start from a new one.
func TestFreshClientAfterLogout(t *testing.T) {
	a := newTestConnector(t).accounts[0].(*waAccount)
	old := a.client()
	a.freshClient()
	if a.client() == old || a.client().Store.ID != nil || a.client().Store == old.Store {
		t.Fatal("freshClient did not create a new, unlinked device")
	}
}

func TestProtect(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	t.Setenv("API_TOKEN", "")
	t.Setenv("ALLOWED_HOSTS", "wavelet.example")
	h := protect(ok)
	try := func(method, host, ctype, origin, auth string) int {
		r := httptest.NewRequest(method, "http://"+host+"/api/send", strings.NewReader("{}"))
		r.Host = host
		if ctype != "" {
			r.Header.Set("Content-Type", ctype)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		}
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for _, c := range []struct {
		name                        string
		method, host, ctype, origin string
		want                        int
	}{
		{"local JSON post", "POST", "127.0.0.1:8780", "application/json", "", 204},
		{"localhost get", "GET", "localhost:8780", "", "", 204},
		{"ipv6 loopback", "GET", "[::1]:8780", "", "", 204},
		{"allowed extra host", "GET", "wavelet.example", "", "", 204},
		{"DNS rebinding host", "GET", "evil.example:8780", "", "", 403},
		{"cross-site page", "POST", "127.0.0.1:8780", "application/json", "https://evil.example", 403},
		{"text/plain post (no preflight)", "POST", "127.0.0.1:8780", "text/plain", "", 415},
	} {
		if got := try(c.method, c.host, c.ctype, c.origin, ""); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
	t.Setenv("API_TOKEN", "s3cret")
	h = protect(ok)
	if got := try("GET", "127.0.0.1", "", "", ""); got != 401 {
		t.Errorf("no token: %d", got)
	}
	if got := try("GET", "127.0.0.1", "", "", "Bearer wrong"); got != 401 {
		t.Errorf("wrong token: %d", got)
	}
	if got := try("GET", "127.0.0.1", "", "", "Bearer s3cret"); got != 204 {
		t.Errorf("right token: %d", got)
	}
}

func TestSendLockVariants(t *testing.T) {
	c := newTestConnector(t)
	c.sendAllow = set("201001234567@s.whatsapp.net")
	for _, to := range []string{"201001234567:3@s.whatsapp.net", "00201001234567", "201001234567@lid", "201001234567@g.us"} {
		if _, err := c.Send(context.Background(), "", to, "hi"); !errors.Is(err, errNotAllowed) {
			t.Errorf("%s got past the lock: %v", to, err)
		}
	}
}

func TestSafeNames(t *testing.T) {
	for _, s := range []string{"", ".", ".."} {
		if safe(s) != "_" {
			t.Errorf("safe(%q) = %q", s, safe(s))
		}
	}
	if len(safe(strings.Repeat("a", 500))) > 200 {
		t.Error("safe did not cap the length")
	}
}

func TestCanonicalChat(t *testing.T) {
	c := newTestConnector(t)
	lid, _ := types.ParseJID("1300045@lid")
	pn, _ := types.ParseJID("201001234567@s.whatsapp.net")
	in := &types.MessageInfo{MessageSource: types.MessageSource{Chat: lid, SenderAlt: pn}}
	if got := c.accounts[0].(*waAccount).canonicalChat(context.Background(), lid, in); got != pn {
		t.Errorf("incoming LID chat = %s, want %s", got, pn)
	}
	out := &types.MessageInfo{MessageSource: types.MessageSource{Chat: lid, IsFromMe: true, RecipientAlt: pn}}
	if got := c.accounts[0].(*waAccount).canonicalChat(context.Background(), lid, out); got != pn {
		t.Errorf("outgoing LID chat = %s, want %s", got, pn)
	}
	grp, _ := types.ParseJID("120363000000000000@g.us")
	if got := c.accounts[0].(*waAccount).canonicalChat(context.Background(), grp, in); got != grp {
		t.Errorf("group changed to %s", got)
	}
}

func TestDatabaseURL(t *testing.T) {
	if _, _, err := OpenDatabase("host=localhost user=wa dbname=x"); err == nil {
		t.Error("keyword connection string accepted as a SQLite path")
	}
}

func TestStateSurvives(t *testing.T) {
	c := newTestConnector(t)
	ctx := context.Background()
	if c.store.GetState(ctx, "pair_wait") != "" {
		t.Fatal("state not empty")
	}
	for _, v := range []string{"a", "b"} {
		if err := c.store.SetState(ctx, "pair_wait", v); err != nil {
			t.Fatal(err)
		}
	}
	if got := c.store.GetState(ctx, "pair_wait"); got != "b" {
		t.Fatalf("state = %q", got)
	}
}

// The management API: list accounts, start linking one, refuse bad numbers and unknown accounts, unlink.
// Nothing here reaches WhatsApp: linking starts in the background and is stopped by unlink.
func TestAccountsAPI(t *testing.T) {
	c := newTestConnector(t)
	srv := httptest.NewServer(routes(c))
	defer srv.Close()
	do := func(method, path, body string, v any) int {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if v != nil {
			_ = json.NewDecoder(resp.Body).Decode(v)
		}
		return resp.StatusCode
	}
	var list []AccountStatus
	if code := do("GET", "/api/accounts", "", &list); code != 200 || len(list) != 1 || list[0].Account != newAccountKey || list[0].Linked {
		t.Fatalf("accounts %d %+v", code, list)
	}
	var r map[string]any
	if code := do("POST", "/api/accounts", `{"phone":"12ab"}`, &r); code != 400 {
		t.Fatalf("bad number accepted: %d %v", code, r)
	}
	// A number takes over the account waiting for a QR code instead of adding a second unlinked device.
	if code := do("POST", "/api/accounts", `{"phone":"+44 7700 900123"}`, &r); code != 200 || r["account"] != "447700900123" {
		t.Fatalf("link: %d %v", code, r)
	}
	if code := do("POST", "/api/accounts", `{"phone":"201001234567"}`, &r); code != 200 {
		t.Fatalf("second link: %d %v", code, r)
	}
	if do("GET", "/api/accounts", "", &list); len(list) != 2 {
		t.Fatalf("want 2 accounts: %+v", list)
	}
	var one AccountStatus
	if code := do("GET", "/api/accounts/+447700900123", "", &one); code != 200 || one.Account != "447700900123" {
		t.Fatalf("one account: %d %+v", code, one)
	}
	if code := do("GET", "/api/accounts/999999999", "", nil); code != 404 {
		t.Fatalf("unknown account: %d", code)
	}
	// With two accounts, sending must say which one.
	if _, err := c.sendingAccount("", netWhatsApp); err == nil {
		t.Fatal("no linked account, yet one was picked to send from")
	}
	if _, err := c.Account(""); err == nil || !strings.Contains(err.Error(), "several") {
		t.Fatalf("ambiguous account: %v", err)
	}
	if code := do("DELETE", "/api/accounts/447700900123", "", &r); code != 200 {
		t.Fatalf("unlink: %d %v", code, r)
	}
	if code := do("DELETE", "/api/accounts/447700900123", "", nil); code != 404 {
		t.Fatalf("unlink twice: %d", code)
	}
	if do("GET", "/api/accounts", "", &list); len(list) != 1 || list[0].Account != "201001234567" {
		t.Fatalf("after unlink: %+v", list)
	}
	var st Settings
	if code := do("GET", "/api/settings", "", &st); code != 200 || len(st.SendAllow) != 1 {
		t.Fatalf("settings %d %+v", code, st)
	}
	var h map[string]any
	if code := do("GET", "/api/health", "", &h); code != 200 || h["ok"] != true {
		t.Fatalf("health %d %v", code, h)
	}
}

func TestNetworkOf(t *testing.T) {
	if networkOf("tg:447700900456") != netTelegram || networkOf("tg:-100789") != netTelegram ||
		networkOf("447700900456") != netWhatsApp || networkOf("123@g.us") != netWhatsApp {
		t.Fatal("networkOf")
	}
}

func TestAccountName(t *testing.T) {
	for in, want := range map[string]string{
		"+44 7700 900456": "447700900456", "447700900456@s.whatsapp.net": "447700900456",
		"447700900456:12@s.whatsapp.net": "447700900456", " 44-7700-900123 ": "447700900123", "new": "new",
		"tg:+44 7700 900456": "tg:447700900456", "TG:447700900456": "tg:447700900456", "tg:new": "tg:new",
	} {
		if got := accountName(in); got != want {
			t.Errorf("accountName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wavelet.env")
	os.WriteFile(path, []byte("# comment\nWAVELET_T1=one\nexport WAVELET_T2 = \"two words\"\nWAVELET_T3=kept\n"), 0o600)
	t.Setenv("WAVELET_T3", "from env")
	t.Setenv("WAVELET_T1", "")
	os.Unsetenv("WAVELET_T1")
	t.Setenv("WAVELET_T2", "")
	os.Unsetenv("WAVELET_T2")
	rest, err := loadConfig([]string{"status", "--config", path})
	if err != nil || len(rest) != 1 || rest[0] != "status" {
		t.Fatalf("args %v, %v", rest, err)
	}
	if os.Getenv("WAVELET_T1") != "one" || os.Getenv("WAVELET_T2") != "two words" || os.Getenv("WAVELET_T3") != "from env" {
		t.Fatalf("got %q %q %q", os.Getenv("WAVELET_T1"), os.Getenv("WAVELET_T2"), os.Getenv("WAVELET_T3"))
	}
	if _, err := loadConfig([]string{"--config=" + path + ".missing"}); err == nil {
		t.Fatal("a missing --config file was ignored")
	}
}
