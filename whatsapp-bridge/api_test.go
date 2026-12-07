package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
)

const testToken = "test-token-that-is-at-least-thirty-two-characters"

var (
	testOwnJID    = types.JID{User: "15550000001", Server: types.DefaultUserServer, Device: 7}
	testOwnLID    = types.JID{User: "200000000000000", Server: types.HiddenUserServer, Device: 7}
	testDirectPN  = types.JID{User: "15550000002", Server: types.DefaultUserServer}
	testGroup     = types.JID{User: "120363000000000001", Server: types.GroupServer}
	testMemberLID = types.JID{User: "200000000000001", Server: types.HiddenUserServer}
	testMemberPN  = types.JID{User: "15550000003", Server: types.DefaultUserServer}
	testOtherLID  = types.JID{User: "200000000000002", Server: types.HiddenUserServer}
	testOtherPN   = types.JID{User: "15550000005", Server: types.DefaultUserServer}
	testUnknown   = types.JID{User: "200000000000003", Server: types.HiddenUserServer}
)

// newTestBridge builds a REST mux around a whatsmeow client that is never
// connected, so no request in these tests can reach WhatsApp. It also returns
// the media staging root.
func newTestBridge(t *testing.T) (*whatsmeow.Client, *MessageStore, http.Handler, string) {
	t.Helper()
	ctx := context.Background()
	directory := t.TempDir()

	container, err := sqlstore.New(ctx, "sqlite3", "file:"+filepath.Join(directory, "whatsapp.db")+"?_foreign_keys=on", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { container.Close() })
	for lid, pn := range map[types.JID]types.JID{testMemberLID: testMemberPN, testOtherLID: testOtherPN} {
		if err := container.LIDMap.PutLIDMapping(ctx, lid, pn); err != nil {
			t.Fatal(err)
		}
	}
	device := container.NewDevice()
	ownJID := testOwnJID
	device.ID = &ownJID
	device.LID = testOwnLID
	device.LIDs = container.LIDMap
	client := whatsmeow.NewClient(device, nil)

	db, err := sql.Open("sqlite3", "file:"+filepath.Join(directory, "messages.db")+"?_foreign_keys=on")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(messageStoreSchema); err != nil {
		t.Fatal(err)
	}
	messageStore := &MessageStore{db: db}
	t.Cleanup(func() { messageStore.Close() })

	now := time.Now()
	for _, chat := range []types.JID{testDirectPN, testGroup} {
		if err := messageStore.StoreChat(chat.String(), "chat", now); err != nil {
			t.Fatal(err)
		}
	}
	messages := []struct {
		id, chat, sender, content string
		fromMe                    bool
	}{
		{"DIRECT1", testDirectPN.String(), testDirectPN.User, "hello", false},
		{"DIRECT2", testDirectPN.String(), testDirectPN.User, "second", false},
		{"MINE1", testDirectPN.String(), testOwnJID.User, "mine", true},
		{"GROUP1", testGroup.String(), testMemberLID.User, "from member", false},
		{"GROUP2", testGroup.String(), testOtherLID.User, "from other", false},
		{"GROUP3", testGroup.String(), testUnknown.User, "from unknown", false},
	}
	for _, message := range messages {
		if err := messageStore.StoreMessage(message.id, message.chat, message.sender, message.content, now, message.fromMe,
			"", "", "", nil, nil, nil, 0, true); err != nil {
			t.Fatal(err)
		}
	}

	mediaRoot := t.TempDir()
	return client, messageStore, newRESTMux(client, messageStore, 8081, testToken, mediaRoot), mediaRoot
}

func postJSON(t *testing.T, handler http.Handler, path string, body any, authenticated bool) (*httptest.ResponseRecorder, SendMessageResponse) {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(encoded))
	request.Header.Set("Content-Type", "application/json")
	if authenticated {
		request.Header.Set("Authorization", "Bearer "+testToken)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	var response SendMessageResponse
	_ = json.Unmarshal(recorder.Body.Bytes(), &response)
	return recorder, response
}

func TestWriteEndpointsRequireTokenAndLocalOrigin(t *testing.T) {
	_, _, handler, _ := newTestBridge(t)
	for _, path := range []string{"/api/send", "/api/react", "/api/mark-read", "/api/status"} {
		recorder, _ := postJSON(t, handler, path, map[string]string{}, false)
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("%s without token: expected 401, got %d", path, recorder.Code)
		}

		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+testToken)
		request.Header.Set("Origin", "https://attacker.example")
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusForbidden {
			t.Fatalf("%s from remote origin: expected 403, got %d", path, recorder.Code)
		}

		request = httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+testToken)
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s with GET: expected 405, got %d", path, recorder.Code)
		}
	}
}

func TestWriteEndpointsRejectOversizedBodies(t *testing.T) {
	_, _, handler, _ := newTestBridge(t)
	// A valid request padded with an unknown field: only the body limit can reject it.
	oversized := map[string]string{"chat_jid": testDirectPN.String(), "message_id": "DIRECT1", "emoji": "👍",
		"padding": strings.Repeat("x", int(maxJSONBodyBytes))}
	recorder, response := postJSON(t, handler, "/api/react", oversized, true)
	if recorder.Code != http.StatusBadRequest || response.Message != "Invalid request format" {
		t.Fatalf("oversized body: expected the body limit to reject it, got %d %+v", recorder.Code, response)
	}
}

func TestHealthzShapeIsUnchanged(t *testing.T) {
	_, _, handler, _ := newTestBridge(t)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body) != 2 || body["ok"] != true || body["connected"] != false {
		t.Fatalf("installer probe expects exactly ok and connected, got %v", body)
	}
}

func TestStatusReportsConnectionWithoutSecrets(t *testing.T) {
	_, _, handler, _ := newTestBridge(t)
	recorder, _ := postJSON(t, handler, "/api/status", map[string]string{}, true)
	if recorder.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", recorder.Code)
	}
	var status map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	expected := map[string]any{
		"connected": false,
		"logged_in": false,
		"paired":    true,
		"own_jid":   "15550000001@s.whatsapp.net",
	}
	if len(status) != len(expected) {
		t.Fatalf("unexpected status fields: %v", status)
	}
	for key, value := range expected {
		if status[key] != value {
			t.Fatalf("status[%s]: expected %v, got %v", key, value, status[key])
		}
	}
	if strings.Contains(recorder.Body.String(), testToken) {
		t.Fatal("status must not echo the token")
	}
}

func TestReactValidation(t *testing.T) {
	_, _, handler, _ := newTestBridge(t)
	thumbsUp := "👍"
	text := "ok"
	spaced := "👍 👍"
	cases := []struct {
		name   string
		body   map[string]any
		status int
	}{
		{"missing emoji", map[string]any{"chat_jid": testDirectPN.String(), "message_id": "DIRECT1"}, http.StatusBadRequest},
		{"text emoji", map[string]any{"chat_jid": testDirectPN.String(), "message_id": "DIRECT1", "emoji": text}, http.StatusBadRequest},
		{"spaced emoji", map[string]any{"chat_jid": testDirectPN.String(), "message_id": "DIRECT1", "emoji": spaced}, http.StatusBadRequest},
		{"broadcast chat", map[string]any{"chat_jid": "status@broadcast", "message_id": "DIRECT1", "emoji": thumbsUp}, http.StatusBadRequest},
		{"phone instead of JID", map[string]any{"chat_jid": testDirectPN.User, "message_id": "DIRECT1", "emoji": thumbsUp}, http.StatusBadRequest},
		{"bad message ID", map[string]any{"chat_jid": testDirectPN.String(), "message_id": "../x", "emoji": thumbsUp}, http.StatusBadRequest},
		{"unknown message", map[string]any{"chat_jid": testDirectPN.String(), "message_id": "NOPE", "emoji": thumbsUp}, http.StatusNotFound},
		{"message from another chat", map[string]any{"chat_jid": testDirectPN.String(), "message_id": "GROUP1", "emoji": thumbsUp}, http.StatusNotFound},
	}
	for _, testCase := range cases {
		recorder, response := postJSON(t, handler, "/api/react", testCase.body, true)
		if recorder.Code != testCase.status || response.Success || response.Uncertain {
			t.Fatalf("%s: expected %d without success, got %d %+v", testCase.name, testCase.status, recorder.Code, response)
		}
	}
}

func TestValidReactionAndRemovalStopAtConnectionCheck(t *testing.T) {
	_, _, handler, _ := newTestBridge(t)
	for _, emoji := range []string{"👍", ""} {
		recorder, response := postJSON(t, handler, "/api/react",
			map[string]any{"chat_jid": testGroup.String(), "message_id": "GROUP1", "emoji": emoji}, true)
		if recorder.Code != http.StatusInternalServerError || response.Message != "Not connected to WhatsApp" {
			t.Fatalf("emoji %q: expected the not-connected stop, got %d %+v", emoji, recorder.Code, response)
		}
	}
}

func TestMarkReadValidation(t *testing.T) {
	_, _, handler, _ := newTestBridge(t)
	tooMany := make([]string, maxMarkReadMessageIDs+1)
	for index := range tooMany {
		tooMany[index] = "ID" + strings.Repeat("A", index+1)
	}
	cases := []struct {
		name   string
		body   map[string]any
		status int
	}{
		{"no IDs", map[string]any{"chat_jid": testDirectPN.String(), "message_ids": []string{}}, http.StatusBadRequest},
		{"too many IDs", map[string]any{"chat_jid": testDirectPN.String(), "message_ids": tooMany}, http.StatusBadRequest},
		{"duplicate IDs", map[string]any{"chat_jid": testDirectPN.String(), "message_ids": []string{"DIRECT1", "DIRECT1"}}, http.StatusBadRequest},
		{"own message", map[string]any{"chat_jid": testDirectPN.String(), "message_ids": []string{"DIRECT1", "MINE1"}}, http.StatusBadRequest},
		{"mixed group senders", map[string]any{"chat_jid": testGroup.String(), "message_ids": []string{"GROUP1", "GROUP2"}}, http.StatusBadRequest},
		{"sender missing from the LID map", map[string]any{"chat_jid": testGroup.String(), "message_ids": []string{"GROUP3"}}, http.StatusBadRequest},
		{"unknown message", map[string]any{"chat_jid": testDirectPN.String(), "message_ids": []string{"DIRECT1", "NOPE"}}, http.StatusNotFound},
		{"invalid chat", map[string]any{"chat_jid": "x@newsletter", "message_ids": []string{"DIRECT1"}}, http.StatusBadRequest},
	}
	for _, testCase := range cases {
		recorder, response := postJSON(t, handler, "/api/mark-read", testCase.body, true)
		if recorder.Code != testCase.status || response.Success {
			t.Fatalf("%s: expected %d without success, got %d %+v", testCase.name, testCase.status, recorder.Code, response)
		}
	}

	recorder, response := postJSON(t, handler, "/api/mark-read",
		map[string]any{"chat_jid": testGroup.String(), "message_ids": []string{"GROUP1", "GROUP2"}}, true)
	if !strings.Contains(response.Message, "same sender") {
		t.Fatalf("mixed senders must be rejected for that reason, got %+v", response)
	}

	recorder, response = postJSON(t, handler, "/api/mark-read",
		map[string]any{"chat_jid": testDirectPN.String(), "message_ids": []string{"DIRECT1", "DIRECT2"}}, true)
	if recorder.Code != http.StatusInternalServerError || response.Message != "Not connected to WhatsApp" {
		t.Fatalf("valid request: expected the not-connected stop, got %d %+v", recorder.Code, response)
	}
}

func TestSendReplyValidation(t *testing.T) {
	_, _, handler, mediaRoot := newTestBridge(t)
	stagedImage := filepath.Join(mediaRoot, "x.jpg")
	if err := os.WriteFile(stagedImage, []byte("image"), 0600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		body   map[string]any
		status int
	}{
		{"reply with media", map[string]any{"recipient": testDirectPN.String(), "message": "hi", "media_path": stagedImage, "quoted_message_id": "DIRECT1"}, http.StatusBadRequest},
		{"bad quoted ID", map[string]any{"recipient": testDirectPN.String(), "message": "hi", "quoted_message_id": "a b"}, http.StatusBadRequest},
		{"quoted message from another chat", map[string]any{"recipient": testDirectPN.String(), "message": "hi", "quoted_message_id": "GROUP1"}, http.StatusNotFound},
	}
	for _, testCase := range cases {
		recorder, response := postJSON(t, handler, "/api/send", testCase.body, true)
		if recorder.Code != testCase.status || response.Success {
			t.Fatalf("%s: expected %d without success, got %d %+v", testCase.name, testCase.status, recorder.Code, response)
		}
	}

	recorder, response := postJSON(t, handler, "/api/send",
		map[string]any{"recipient": testDirectPN.User, "message": "hi", "quoted_message_id": "DIRECT1"}, true)
	if recorder.Code != http.StatusInternalServerError || response.Message != "Not connected to WhatsApp" {
		t.Fatalf("valid reply: expected the not-connected stop, got %d %+v", recorder.Code, response)
	}
}

func TestReferencedSender(t *testing.T) {
	client, _, _, _ := newTestBridge(t)
	ctx := context.Background()
	lids := client.Store.LIDs
	own := client.Store.GetJID()
	ownLID := client.Store.GetLID()
	cases := []struct {
		name     string
		chat     types.JID
		sender   string
		fromMe   bool
		expected types.JID
	}{
		{"direct message", testDirectPN, testDirectPN.User, false, testDirectPN},
		{"own message by phone", testGroup, testOwnJID.User, true, testOwnJID.ToNonAD()},
		{"own message by LID", testGroup, testOwnLID.User, true, testOwnLID.ToNonAD()},
		{"group member by LID", testGroup, testMemberLID.User, false, testMemberLID},
		{"group member by phone", testGroup, testMemberPN.User, false, testMemberPN},
		{"group member with full JID", testGroup, testUnknown.String(), false, testUnknown},
	}
	for _, testCase := range cases {
		got, err := referencedSender(ctx, lids, own, ownLID, testCase.chat, testCase.sender, testCase.fromMe)
		if err != nil || got != testCase.expected {
			t.Fatalf("%s: expected %v, got %v (%v)", testCase.name, testCase.expected, got, err)
		}
	}
	for _, sender := range []string{"", testUnknown.User} {
		if _, err := referencedSender(ctx, lids, own, ownLID, testGroup, sender, false); err == nil {
			t.Fatalf("group sender %q unknown to the LID map must be rejected, not guessed", sender)
		}
	}

	key := client.BuildReaction(testGroup, testMemberLID, "GROUP1", "👍").GetReactionMessage().GetKey()
	if key.GetFromMe() || key.GetParticipant() != testMemberLID.String() || key.GetRemoteJID() != testGroup.String() {
		t.Fatalf("unexpected reaction key for a group member: %v", key)
	}
	ownKey := client.BuildReaction(testDirectPN, testOwnJID.ToNonAD(), "MINE1", "👍").GetReactionMessage().GetKey()
	if !ownKey.GetFromMe() || ownKey.GetParticipant() != "" {
		t.Fatalf("unexpected reaction key for an own message: %v", ownKey)
	}
}

func TestBuildTextMessageReply(t *testing.T) {
	plain := buildTextMessage("hi", nil)
	if plain.GetConversation() != "hi" || plain.GetExtendedTextMessage() != nil {
		t.Fatalf("plain text must stay a conversation message: %v", plain)
	}
	reply := buildTextMessage("hi", quotedContextInfo("GROUP1", testMemberLID, "from member"))
	extended := reply.GetExtendedTextMessage()
	info := extended.GetContextInfo()
	if extended.GetText() != "hi" || info.GetStanzaID() != "GROUP1" || info.GetParticipant() != testMemberLID.String() ||
		info.GetQuotedMessage().GetConversation() != "from member" {
		t.Fatalf("unexpected reply message: %v", reply)
	}
}

func TestValidateReaction(t *testing.T) {
	for _, valid := range []string{"", "👍", "❤️", "1️⃣", "👨‍👩‍👧‍👦", "🏳️‍🌈"} {
		if err := validateReaction(valid); err != nil {
			t.Fatalf("expected %q to be accepted: %v", valid, err)
		}
	}
	for _, invalid := range []string{"ok", "1", " ", "é", "日本", "a😀", "👍\u200b", "\u202e👍", "\u2060", "👍\n", "👍 👍",
		strings.Repeat("👍", 17), string([]byte{0xff})} {
		if err := validateReaction(invalid); err == nil {
			t.Fatalf("expected %q to be rejected", invalid)
		}
	}
}

func TestParseChatJID(t *testing.T) {
	for _, valid := range []string{"15550000002@s.whatsapp.net", "200000000000001@lid", "120363000000000001@g.us", "15550000002:3@s.whatsapp.net"} {
		jid, err := parseChatJID(valid)
		if err != nil || jid.Device != 0 {
			t.Fatalf("expected %q to be accepted without device, got %v %v", valid, jid, err)
		}
	}
	for _, invalid := range []string{"", "15550000002", "status@broadcast", "1@newsletter", "a@b@g.us", "@g.us"} {
		if _, err := parseChatJID(invalid); err == nil {
			t.Fatalf("expected %q to be rejected", invalid)
		}
	}
}
