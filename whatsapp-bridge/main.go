package main

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdp/qrterminal"

	"bytes"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	whatsmeowStore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
)

// Message represents a chat message for our client
type Message struct {
	Time      time.Time
	Sender    string
	Content   string
	IsFromMe  bool
	MediaType string
	Filename  string
}

// Database handler for storing message history
type MessageStore struct {
	db *sql.DB
}

const messageStoreSchema = `
	CREATE TABLE IF NOT EXISTS chats (
		jid TEXT PRIMARY KEY,
		name TEXT,
		last_message_time TIMESTAMP
	);

	CREATE TABLE IF NOT EXISTS messages (
		id TEXT,
		chat_jid TEXT,
		sender TEXT,
		content TEXT,
		timestamp TIMESTAMP,
		is_from_me BOOLEAN,
		media_type TEXT,
		filename TEXT,
		url TEXT,
		media_key BLOB,
		file_sha256 BLOB,
		file_enc_sha256 BLOB,
		file_length INTEGER,
		live INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (id, chat_jid),
		FOREIGN KEY (chat_jid) REFERENCES chats(jid)
	);
`

// Initialize message store
func NewMessageStore() (*MessageStore, error) {
	// Create directory for database if it doesn't exist
	if err := os.MkdirAll("store", 0700); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}
	if err := os.Chmod("store", 0700); err != nil {
		return nil, fmt.Errorf("failed to secure store directory: %v", err)
	}

	// Open SQLite database for messages
	db, err := sql.Open("sqlite3", "file:store/messages.db?_foreign_keys=on")
	if err != nil {
		return nil, fmt.Errorf("failed to open message database: %v", err)
	}

	// Create tables if they don't exist
	_, err = db.Exec(messageStoreSchema)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to create tables: %v", err)
	}
	if err := migrateMessageStore(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to migrate message database: %v", err)
	}
	if err := os.Chmod("store/messages.db", 0600); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to secure message database: %v", err)
	}

	return &MessageStore{db: db}, nil
}

// migrateMessageStore adds the columns newer bridges write to a store created by an older one.
// live marks a message received as it happened, as opposed to one restored by a history
// sync: the MCP server's message.received event reports live messages only.
func migrateMessageStore(db *sql.DB) error {
	rows, err := db.Query("SELECT name FROM pragma_table_info('messages')")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == "live" {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.Exec("ALTER TABLE messages ADD COLUMN live INTEGER NOT NULL DEFAULT 0")
	if err != nil && strings.Contains(err.Error(), "duplicate column name") {
		return nil // another bridge starting at the same moment added it first
	}
	return err
}

// Close the database connection
func (store *MessageStore) Close() error {
	return store.db.Close()
}

// Store a chat in the database
func (store *MessageStore) StoreChat(jid, name string, lastMessageTime time.Time) error {
	_, err := store.db.Exec(
		"INSERT OR REPLACE INTO chats (jid, name, last_message_time) VALUES (?, ?, ?)",
		jid, name, lastMessageTime,
	)
	return err
}

// Store a message in the database
// live is true for a message received as it happened, false for one restored by a history sync.
func (store *MessageStore) StoreMessage(id, chatJID, sender, content string, timestamp time.Time, isFromMe bool,
	mediaType, filename, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64, live bool) error {
	// Only store if there's actual content or media
	if content == "" && mediaType == "" {
		return nil
	}

	// A history sync never overwrites a message already stored: replacing it would give it a
	// new rowid and clear its live flag, so a live message not yet reported would be lost.
	insert := "INSERT OR REPLACE"
	if !live {
		insert = "INSERT OR IGNORE"
	}
	_, err := store.db.Exec(
		insert+` INTO messages 
		(id, chat_jid, sender, content, timestamp, is_from_me, media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length, live) 
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, chatJID, sender, content, timestamp, isFromMe, mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, live,
	)
	return err
}

// Get messages from a chat
func (store *MessageStore) GetMessages(chatJID string, limit int) ([]Message, error) {
	rows, err := store.db.Query(
		"SELECT sender, content, timestamp, is_from_me, media_type, filename FROM messages WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?",
		chatJID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var messages []Message
	for rows.Next() {
		var msg Message
		var timestamp time.Time
		err := rows.Scan(&msg.Sender, &msg.Content, &timestamp, &msg.IsFromMe, &msg.MediaType, &msg.Filename)
		if err != nil {
			return nil, err
		}
		msg.Time = timestamp
		messages = append(messages, msg)
	}

	return messages, nil
}

// Get all chats
func (store *MessageStore) GetChats() (map[string]time.Time, error) {
	rows, err := store.db.Query("SELECT jid, last_message_time FROM chats ORDER BY last_message_time DESC")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	chats := make(map[string]time.Time)
	for rows.Next() {
		var jid string
		var lastMessageTime time.Time
		err := rows.Scan(&jid, &lastMessageTime)
		if err != nil {
			return nil, err
		}
		chats[jid] = lastMessageTime
	}

	return chats, nil
}

// GetMessageReference returns what a reply, reaction or read receipt needs to
// point at a stored message. It returns sql.ErrNoRows when the chat has no
// message with this ID.
func (store *MessageStore) GetMessageReference(id, chatJID string) (sender string, content string, isFromMe bool, err error) {
	var storedSender, storedContent sql.NullString
	err = store.db.QueryRow(
		"SELECT sender, content, is_from_me FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&storedSender, &storedContent, &isFromMe)
	return storedSender.String, storedContent.String, isFromMe, err
}

// Extract text content from a message
func extractTextContent(msg *waProto.Message) string {
	if msg == nil {
		return ""
	}

	// Try to get text content
	if text := msg.GetConversation(); text != "" {
		return text
	} else if extendedText := msg.GetExtendedTextMessage(); extendedText != nil {
		return extendedText.GetText()
	}

	// For now, we're ignoring non-text messages
	return ""
}

// SendMessageResponse represents the response for the send message API
type SendMessageResponse struct {
	Success   bool   `json:"success"`
	Uncertain bool   `json:"uncertain"`
	Message   string `json:"message"`
}

func operationError(operation string, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return fmt.Sprintf("UNCERTAIN: %s did not complete before its deadline: %v", operation, err)
	}
	return fmt.Sprintf("Error %s: %v", operation, err)
}

// SendMessageRequest represents the request body for the send message API
type SendMessageRequest struct {
	Recipient       string `json:"recipient"`
	Message         string `json:"message"`
	MediaPath       string `json:"media_path,omitempty"`
	QuotedMessageID string `json:"quoted_message_id,omitempty"`
}

// ReactionRequest represents the request body for the reaction API. Emoji is
// a pointer so that a missing field is rejected instead of removing a reaction.
type ReactionRequest struct {
	ChatJID   string  `json:"chat_jid"`
	MessageID string  `json:"message_id"`
	Emoji     *string `json:"emoji"`
}

// MarkReadRequest represents the request body for the mark-as-read API
type MarkReadRequest struct {
	ChatJID    string   `json:"chat_jid"`
	MessageIDs []string `json:"message_ids"`
}

// StatusResponse reports connection state without message content or secrets
type StatusResponse struct {
	Connected bool   `json:"connected"`
	LoggedIn  bool   `json:"logged_in"`
	Paired    bool   `json:"paired"`
	OwnJID    string `json:"own_jid,omitempty"`
}

const maxMarkReadMessageIDs = 50

var messageIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func isValidMessageID(id string) bool {
	return messageIDPattern.MatchString(id)
}

// isEmojiPart reports whether a rune can appear in an emoji sequence: symbols,
// skin tones, variation selectors, keycap parts, joiners and flag tags.
func isEmojiPart(character rune) bool {
	return unicode.In(character, unicode.So, unicode.Sk, unicode.Mn, unicode.Me) ||
		character == 0x200D || // zero-width joiner
		(character >= 0xE0020 && character <= 0xE007F) || // subdivision flag tags
		character == '#' || character == '*' || (character >= '0' && character <= '9') || // keycap bases
		character == 0x203C || character == 0x2049 // double exclamation, exclamation question
}

// validateReaction accepts an empty string (removes the reaction) or a short
// emoji sequence. Letters, whitespace, control and invisible characters are rejected.
func validateReaction(reaction string) error {
	if reaction == "" {
		return nil
	}
	if len(reaction) > 64 || !utf8.ValidString(reaction) {
		return fmt.Errorf("reaction must be a single emoji")
	}
	hasEmoji := false
	for _, character := range reaction {
		if !isEmojiPart(character) {
			return fmt.Errorf("reaction must be a single emoji")
		}
		if unicode.Is(unicode.So, character) || character == 0x20E3 || character == 0x203C || character == 0x2049 {
			hasEmoji = true
		}
	}
	if !hasEmoji {
		return fmt.Errorf("reaction must be a single emoji")
	}
	return nil
}

// parseRecipientJID turns a phone number or a JID into the chat JID to send to.
func parseRecipientJID(recipient string) (types.JID, error) {
	if strings.Contains(recipient, "@") {
		return types.ParseJID(recipient)
	}
	return types.JID{
		User:   recipient,
		Server: "s.whatsapp.net", // For personal chats
	}, nil
}

// parseChatJID validates a chat JID for reactions and read receipts.
func parseChatJID(value string) (types.JID, error) {
	if strings.Count(value, "@") != 1 {
		return types.EmptyJID, fmt.Errorf("invalid chat JID")
	}
	jid, err := types.ParseJID(value)
	if err != nil || jid.User == "" {
		return types.EmptyJID, fmt.Errorf("invalid chat JID")
	}
	switch jid.Server {
	case types.DefaultUserServer, types.HiddenUserServer, types.GroupServer:
		return jid.ToNonAD(), nil
	default:
		return types.EmptyJID, fmt.Errorf("chat JID must be a person or group chat")
	}
}

// referencedSender rebuilds the full JID of a stored message's author. The
// store keeps only the user part for live messages, so in groups the server is
// recovered from the LID map. An unknown group sender is an error rather than a
// guess, so a reaction or receipt never targets the wrong participant.
func referencedSender(ctx context.Context, lids whatsmeowStore.LIDStore, ownJID, ownLID, chat types.JID, storedSender string, isFromMe bool) (types.JID, error) {
	if isFromMe {
		// Live messages store the identity the chat used: our LID in LID-addressed chats.
		if !ownLID.IsEmpty() && strings.Split(storedSender, "@")[0] == ownLID.User {
			return ownLID.ToNonAD(), nil
		}
		return ownJID.ToNonAD(), nil
	}
	if chat.Server != types.GroupServer {
		return chat.ToNonAD(), nil
	}
	if storedSender == "" {
		return types.EmptyJID, fmt.Errorf("the sender of this group message is unknown")
	}
	if strings.Contains(storedSender, "@") {
		sender, err := types.ParseJID(storedSender)
		if err != nil {
			return types.EmptyJID, fmt.Errorf("the sender of this group message is invalid")
		}
		return sender.ToNonAD(), nil
	}
	lid := types.JID{User: storedSender, Server: types.HiddenUserServer}
	if pn, err := lids.GetPNForLID(ctx, lid); err == nil && !pn.IsEmpty() {
		return lid, nil
	}
	pn := types.JID{User: storedSender, Server: types.DefaultUserServer}
	if mappedLID, err := lids.GetLIDForPN(ctx, pn); err == nil && !mappedLID.IsEmpty() {
		return pn, nil
	}
	return types.EmptyJID, fmt.Errorf("the sender of this group message is not in the LID map yet")
}

// quotedContextInfo builds the reply metadata for a stored message. Only the
// text of the quoted message is stored locally, so a quoted media message is
// sent with its caption-less text (usually empty) and its ID.
func quotedContextInfo(messageID string, sender types.JID, content string) *waProto.ContextInfo {
	contextInfo := &waProto.ContextInfo{
		StanzaID:      proto.String(messageID),
		QuotedMessage: &waProto.Message{Conversation: proto.String(content)},
	}
	if !sender.IsEmpty() {
		contextInfo.Participant = proto.String(sender.String())
	}
	return contextInfo
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(SendMessageResponse{Success: false, Message: message})
}

func writeSendResult(w http.ResponseWriter, success bool, message string) {
	w.Header().Set("Content-Type", "application/json")
	if !success {
		w.WriteHeader(http.StatusInternalServerError)
	}
	json.NewEncoder(w).Encode(SendMessageResponse{
		Success:   success,
		Uncertain: strings.HasPrefix(message, "UNCERTAIN:"),
		Message:   message,
	})
}

// lookupReference finds a stored message in a chat and the JID of its author.
// It writes the HTTP error itself and returns ok=false when the lookup fails.
func lookupReference(ctx context.Context, w http.ResponseWriter, client *whatsmeow.Client, messageStore *MessageStore, chat types.JID, messageID string) (sender types.JID, content string, isFromMe bool, ok bool) {
	storedSender, content, isFromMe, err := messageStore.GetMessageReference(messageID, chat.String())
	if errors.Is(err, sql.ErrNoRows) {
		writeJSONError(w, http.StatusNotFound, "Message not found in this chat. Use the chat JID and message ID returned by list_messages.")
		return types.EmptyJID, "", false, false
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Failed to read the message store")
		return types.EmptyJID, "", false, false
	}
	sender, err = referencedSender(ctx, client.Store.LIDs, client.Store.GetJID(), client.Store.GetLID(), chat, storedSender, isFromMe)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return types.EmptyJID, "", false, false
	}
	return sender, content, isFromMe, true
}

// sendReaction sends (or removes, with an empty reaction) an emoji reaction.
func sendReaction(client *whatsmeow.Client, chat, sender types.JID, messageID, reaction string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}
	sendContext, cancelSend := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelSend()
	if _, err := client.SendMessage(sendContext, chat, client.BuildReaction(chat, sender, messageID, reaction)); err != nil {
		return false, operationError("sending reaction", err)
	}
	if reaction == "" {
		return true, "Reaction removed"
	}
	return true, "Reaction sent"
}

// markMessagesRead sends a read receipt for messages from a single sender.
func markMessagesRead(client *whatsmeow.Client, chat, sender types.JID, messageIDs []string) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}
	receiptContext, cancelReceipt := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelReceipt()
	if err := client.MarkRead(receiptContext, messageIDs, time.Now(), chat, sender); err != nil {
		return false, operationError("sending read receipt", err)
	}
	return true, fmt.Sprintf("Marked %d message(s) as read", len(messageIDs))
}

// buildTextMessage builds a plain text message, or a reply when contextInfo is set.
func buildTextMessage(message string, contextInfo *waProto.ContextInfo) *waProto.Message {
	if contextInfo == nil {
		return &waProto.Message{Conversation: proto.String(message)}
	}
	return &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{
		Text:        proto.String(message),
		ContextInfo: contextInfo,
	}}
}

// Function to send a WhatsApp message. contextInfo, when set, makes the text a
// reply to another message; it is not supported together with media.
func sendWhatsAppMessage(client *whatsmeow.Client, recipient string, message string, mediaPath string, contextInfo *waProto.ContextInfo) (bool, string) {
	if !client.IsConnected() {
		return false, "Not connected to WhatsApp"
	}

	recipientJID, err := parseRecipientJID(recipient)
	if err != nil {
		return false, fmt.Sprintf("Error parsing JID: %v", err)
	}

	msg := &waProto.Message{}

	// Check if we have media to send
	if mediaPath != "" {
		// Read media file
		mediaData, err := os.ReadFile(mediaPath)
		if err != nil {
			return false, fmt.Sprintf("Error reading media file: %v", err)
		}

		// Determine media type and mime type based on file extension
		fileExt := strings.ToLower(mediaPath[strings.LastIndex(mediaPath, ".")+1:])
		var mediaType whatsmeow.MediaType
		var mimeType string

		// Handle different media types
		switch fileExt {
		// Image types
		case "jpg", "jpeg":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/jpeg"
		case "png":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/png"
		case "gif":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/gif"
		case "webp":
			mediaType = whatsmeow.MediaImage
			mimeType = "image/webp"

		// Audio types
		case "ogg":
			mediaType = whatsmeow.MediaAudio
			mimeType = "audio/ogg; codecs=opus"

		// Video types
		case "mp4":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/mp4"
		case "avi":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/avi"
		case "mov":
			mediaType = whatsmeow.MediaVideo
			mimeType = "video/quicktime"

		// Document types (for any other file type)
		default:
			mediaType = whatsmeow.MediaDocument
			mimeType = "application/octet-stream"
		}

		// Upload media to WhatsApp servers
		uploadContext, cancelUpload := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancelUpload()
		resp, err := client.Upload(uploadContext, mediaData, mediaType)
		if err != nil {
			return false, operationError("uploading media", err)
		}

		// Create the appropriate message type based on media type
		switch mediaType {
		case whatsmeow.MediaImage:
			msg.ImageMessage = &waProto.ImageMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaAudio:
			// Handle ogg audio files
			var seconds uint32 = 30 // Default fallback
			var waveform []byte = nil

			// Try to analyze the ogg file
			if strings.Contains(mimeType, "ogg") {
				analyzedSeconds, analyzedWaveform, err := analyzeOggOpus(mediaData)
				if err == nil {
					seconds = analyzedSeconds
					waveform = analyzedWaveform
				} else {
					return false, fmt.Sprintf("Failed to analyze Ogg Opus file: %v", err)
				}
			} else {
				fmt.Printf("Not an Ogg Opus file: %s\n", mimeType)
			}

			msg.AudioMessage = &waProto.AudioMessage{
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
				Seconds:       proto.Uint32(seconds),
				PTT:           proto.Bool(true),
				Waveform:      waveform,
			}
		case whatsmeow.MediaVideo:
			msg.VideoMessage = &waProto.VideoMessage{
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		case whatsmeow.MediaDocument:
			msg.DocumentMessage = &waProto.DocumentMessage{
				Title:         proto.String(mediaPath[strings.LastIndex(mediaPath, "/")+1:]),
				Caption:       proto.String(message),
				Mimetype:      proto.String(mimeType),
				URL:           &resp.URL,
				DirectPath:    &resp.DirectPath,
				MediaKey:      resp.MediaKey,
				FileEncSHA256: resp.FileEncSHA256,
				FileSHA256:    resp.FileSHA256,
				FileLength:    &resp.FileLength,
			}
		}
	} else {
		msg = buildTextMessage(message, contextInfo)
	}

	// Send message
	sendContext, cancelSend := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelSend()
	_, err = client.SendMessage(sendContext, recipientJID, msg)

	if err != nil {
		return false, operationError("sending message", err)
	}

	return true, fmt.Sprintf("Message sent to %s", recipient)
}

// Extract media info from a message
func extractMediaInfo(msg *waProto.Message) (mediaType string, filename string, url string, mediaKey []byte, fileSHA256 []byte, fileEncSHA256 []byte, fileLength uint64) {
	if msg == nil {
		return "", "", "", nil, nil, nil, 0
	}

	// Check for image message
	if img := msg.GetImageMessage(); img != nil {
		return "image", "image_" + time.Now().Format("20060102_150405") + ".jpg",
			img.GetURL(), img.GetMediaKey(), img.GetFileSHA256(), img.GetFileEncSHA256(), img.GetFileLength()
	}

	// Check for video message
	if vid := msg.GetVideoMessage(); vid != nil {
		return "video", "video_" + time.Now().Format("20060102_150405") + ".mp4",
			vid.GetURL(), vid.GetMediaKey(), vid.GetFileSHA256(), vid.GetFileEncSHA256(), vid.GetFileLength()
	}

	// Check for audio message
	if aud := msg.GetAudioMessage(); aud != nil {
		return "audio", "audio_" + time.Now().Format("20060102_150405") + ".ogg",
			aud.GetURL(), aud.GetMediaKey(), aud.GetFileSHA256(), aud.GetFileEncSHA256(), aud.GetFileLength()
	}

	// Check for document message
	if doc := msg.GetDocumentMessage(); doc != nil {
		filename := safeMediaFilename(doc.GetFileName(), "document_"+time.Now().Format("20060102_150405"))
		return "document", filename,
			doc.GetURL(), doc.GetMediaKey(), doc.GetFileSHA256(), doc.GetFileEncSHA256(), doc.GetFileLength()
	}

	return "", "", "", nil, nil, nil, 0
}

func safeMediaFilename(filename, fallback string) string {
	filename = strings.ReplaceAll(filename, "\\", "/")
	filename = filepath.Base(filename)
	if filename == "" || filename == "." || filename == ".." {
		return fallback
	}
	filename = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r == '/' || r == '\\' {
			return -1
		}
		return r
	}, filename)
	if filename == "" || filename == "." || filename == ".." {
		return fallback
	}
	if len(filename) > 200 {
		extension := filepath.Ext(filename)
		baseLength := 200 - len(extension)
		if baseLength < 1 {
			return fallback
		}
		filename = filename[:baseLength] + extension
	}
	return filename
}

// Handle regular incoming messages with media support
func handleMessage(client *whatsmeow.Client, messageStore *MessageStore, msg *events.Message, logger waLog.Logger) {
	// Save message to database
	chatJID := msg.Info.Chat.String()
	sender := msg.Info.Sender.User

	// Get appropriate chat name (pass nil for conversation since we don't have one for regular messages)
	name := GetChatName(client, messageStore, msg.Info.Chat, chatJID, nil, sender, logger)

	// Update chat in database with the message timestamp (keeps last message time updated)
	err := messageStore.StoreChat(chatJID, name, msg.Info.Timestamp)
	if err != nil {
		logger.Warnf("Failed to store chat: %v", err)
	}

	// Extract text content
	content := extractTextContent(msg.Message)

	// Extract media info
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength := extractMediaInfo(msg.Message)

	// Skip if there's no content and no media
	if content == "" && mediaType == "" {
		return
	}

	// Store message in database
	err = messageStore.StoreMessage(
		msg.Info.ID,
		chatJID,
		sender,
		content,
		msg.Info.Timestamp,
		msg.Info.IsFromMe,
		mediaType,
		filename,
		url,
		mediaKey,
		fileSHA256,
		fileEncSHA256,
		fileLength,
		true,
	)

	if err != nil {
		logger.Warnf("Failed to store message: %v", err)
	}
}

// DownloadMediaRequest represents the request body for the download media API
type DownloadMediaRequest struct {
	MessageID string `json:"message_id"`
	ChatJID   string `json:"chat_jid"`
}

// DownloadMediaResponse represents the response for the download media API
type DownloadMediaResponse struct {
	Success  bool   `json:"success"`
	Message  string `json:"message"`
	Filename string `json:"filename,omitempty"`
	Path     string `json:"path,omitempty"`
}

// Store additional media info in the database
func (store *MessageStore) StoreMediaInfo(id, chatJID, url string, mediaKey, fileSHA256, fileEncSHA256 []byte, fileLength uint64) error {
	_, err := store.db.Exec(
		"UPDATE messages SET url = ?, media_key = ?, file_sha256 = ?, file_enc_sha256 = ?, file_length = ? WHERE id = ? AND chat_jid = ?",
		url, mediaKey, fileSHA256, fileEncSHA256, fileLength, id, chatJID,
	)
	return err
}

// Get media info from the database
func (store *MessageStore) GetMediaInfo(id, chatJID string) (string, string, string, []byte, []byte, []byte, uint64, error) {
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64

	err := store.db.QueryRow(
		"SELECT media_type, filename, url, media_key, file_sha256, file_enc_sha256, file_length FROM messages WHERE id = ? AND chat_jid = ?",
		id, chatJID,
	).Scan(&mediaType, &filename, &url, &mediaKey, &fileSHA256, &fileEncSHA256, &fileLength)

	return mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err
}

// MediaDownloader implements the whatsmeow.DownloadableMessage interface
type MediaDownloader struct {
	URL           string
	DirectPath    string
	MediaKey      []byte
	FileLength    uint64
	FileSHA256    []byte
	FileEncSHA256 []byte
	MediaType     whatsmeow.MediaType
}

// GetDirectPath implements the DownloadableMessage interface
func (d *MediaDownloader) GetDirectPath() string {
	return d.DirectPath
}

// GetURL implements the DownloadableMessage interface
func (d *MediaDownloader) GetURL() string {
	return d.URL
}

// GetMediaKey implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaKey() []byte {
	return d.MediaKey
}

// GetFileLength implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileLength() uint64 {
	return d.FileLength
}

// GetFileSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileSHA256() []byte {
	return d.FileSHA256
}

// GetFileEncSHA256 implements the DownloadableMessage interface
func (d *MediaDownloader) GetFileEncSHA256() []byte {
	return d.FileEncSHA256
}

// GetMediaType implements the DownloadableMessage interface
func (d *MediaDownloader) GetMediaType() whatsmeow.MediaType {
	return d.MediaType
}

// Function to download media from a message
func downloadMedia(client *whatsmeow.Client, messageStore *MessageStore, messageID, chatJID string) (bool, string, string, string, error) {
	// Query the database for the message
	var mediaType, filename, url string
	var mediaKey, fileSHA256, fileEncSHA256 []byte
	var fileLength uint64
	var err error

	// First, check if we already have this file
	chatDir := fmt.Sprintf("store/%s", strings.ReplaceAll(chatJID, ":", "_"))
	localPath := ""

	// Get media info from the database
	mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength, err = messageStore.GetMediaInfo(messageID, chatJID)

	if err != nil {
		// Try to get basic info if extended info isn't available
		err = messageStore.db.QueryRow(
			"SELECT media_type, filename FROM messages WHERE id = ? AND chat_jid = ?",
			messageID, chatJID,
		).Scan(&mediaType, &filename)

		if err != nil {
			return false, "", "", "", fmt.Errorf("failed to find message: %v", err)
		}
	}

	// Check if this is a media message
	if mediaType == "" {
		return false, "", "", "", fmt.Errorf("not a media message")
	}
	filename = safeMediaFilename(filename, "media_"+time.Now().Format("20060102_150405"))

	// Create directory for the chat if it doesn't exist
	if err := os.MkdirAll(chatDir, 0700); err != nil {
		return false, "", "", "", fmt.Errorf("failed to create chat directory: %v", err)
	}
	chatInfo, err := os.Lstat(chatDir)
	if err != nil || !chatInfo.IsDir() || chatInfo.Mode()&os.ModeSymlink != 0 {
		return false, "", "", "", fmt.Errorf("unsafe chat media directory")
	}

	// Generate a local path for the file
	localPath = filepath.Join(chatDir, filename)

	// Get absolute path
	absPath, err := filepath.Abs(localPath)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to get absolute path: %v", err)
	}

	// Check if file already exists
	if info, err := os.Lstat(localPath); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return false, "", "", "", fmt.Errorf("unsafe existing media path")
		}
		return true, mediaType, filename, absPath, nil
	}

	// If we don't have all the media info we need, we can't download
	if url == "" || len(mediaKey) == 0 || len(fileSHA256) == 0 || len(fileEncSHA256) == 0 || fileLength == 0 {
		return false, "", "", "", fmt.Errorf("incomplete media information for download")
	}

	// Extract direct path from URL
	directPath := extractDirectPathFromURL(url)

	// Create a downloader that implements DownloadableMessage
	var waMediaType whatsmeow.MediaType
	switch mediaType {
	case "image":
		waMediaType = whatsmeow.MediaImage
	case "video":
		waMediaType = whatsmeow.MediaVideo
	case "audio":
		waMediaType = whatsmeow.MediaAudio
	case "document":
		waMediaType = whatsmeow.MediaDocument
	default:
		return false, "", "", "", fmt.Errorf("unsupported media type: %s", mediaType)
	}

	downloader := &MediaDownloader{
		URL:           url,
		DirectPath:    directPath,
		MediaKey:      mediaKey,
		FileLength:    fileLength,
		FileSHA256:    fileSHA256,
		FileEncSHA256: fileEncSHA256,
		MediaType:     waMediaType,
	}

	// Download the media using whatsmeow client
	downloadContext, cancelDownload := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancelDownload()
	mediaData, err := client.Download(downloadContext, downloader)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to download media: %v", err)
	}

	// Save the downloaded media to file
	mediaFile, err := os.OpenFile(localPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false, "", "", "", fmt.Errorf("failed to create media file: %v", err)
	}
	if _, err := mediaFile.Write(mediaData); err != nil {
		mediaFile.Close()
		os.Remove(localPath)
		return false, "", "", "", fmt.Errorf("failed to save media file: %v", err)
	}
	if err := mediaFile.Close(); err != nil {
		os.Remove(localPath)
		return false, "", "", "", fmt.Errorf("failed to close media file: %v", err)
	}

	return true, mediaType, filename, absPath, nil
}

// Extract direct path from a WhatsApp media URL
func extractDirectPathFromURL(url string) string {
	// The direct path is typically in the URL, we need to extract it
	// Example URL: https://mmg.whatsapp.net/v/t62.7118-24/13812002_698058036224062_3424455886509161511_n.enc?ccb=11-4&oh=...

	// Find the path part after the domain
	parts := strings.SplitN(url, ".net/", 2)
	if len(parts) < 2 {
		return url // Return original URL if parsing fails
	}

	pathPart := parts[1]

	// Keep the query parameters: WhatsApp's media CDN requires the oh/oe auth
	// tokens carried in the query string. whatsmeow builds the download URL
	// from this directPath and only appends &hash=..., so stripping the query
	// here produces an unauthenticated URL and the CDN returns HTTP 403.

	// Create proper direct path format
	return "/" + pathPart
}

const maxJSONBodyBytes int64 = 1 << 20

func restServerAddress(port int) string {
	return fmt.Sprintf("127.0.0.1:%d", port)
}

func isAllowedOrigin(origin string, port int) bool {
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "http" {
		return false
	}
	hostname := parsed.Hostname()
	if hostname != "127.0.0.1" && hostname != "localhost" {
		return false
	}
	return parsed.Port() == fmt.Sprintf("%d", port)
}

func validateMediaPath(mediaPath, mediaRoot string) (string, error) {
	if mediaRoot == "" {
		return "", fmt.Errorf("WHATSAPP_MEDIA_ROOT is not configured")
	}
	root, err := filepath.EvalSymlinks(mediaRoot)
	if err != nil {
		return "", fmt.Errorf("invalid media root: %w", err)
	}
	target, err := filepath.EvalSymlinks(mediaPath)
	if err != nil {
		return "", fmt.Errorf("invalid media path: %w", err)
	}
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("media path is outside the configured staging directory")
	}
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("media path must point to a regular file")
	}
	return target, nil
}

func loadAuthToken(tokenFile string) (string, error) {
	if tokenFile == "" {
		return "", fmt.Errorf("WHATSAPP_AUTH_TOKEN_FILE is not configured")
	}
	info, err := os.Lstat(tokenFile)
	if err != nil {
		return "", fmt.Errorf("invalid auth token file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return "", fmt.Errorf("auth token file must be a regular file, not a symlink")
	}
	// Windows has no POSIX modes: the file sits in the user's profile,
	// which only the user, SYSTEM and Administrators can read by default.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("auth token file must have mode 600")
	}
	tokenBytes, err := os.ReadFile(tokenFile)
	if err != nil {
		return "", fmt.Errorf("failed to read auth token: %w", err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	if len(token) < 32 {
		return "", fmt.Errorf("auth token must contain at least 32 characters")
	}
	return token, nil
}

func hasValidBearerToken(r *http.Request, token string) bool {
	provided := r.Header.Get("Authorization")
	expected := "Bearer " + token
	return len(provided) == len(expected) && subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) == 1
}

func validateJSONRequest(w http.ResponseWriter, r *http.Request, port int, token string) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if !isAllowedOrigin(r.Header.Get("Origin"), port) {
		http.Error(w, "Origin not allowed", http.StatusForbidden)
		return false
	}
	if !hasValidBearerToken(r, token) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || contentType != "application/json" {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	return true
}

// Start a loopback-only REST API server for the Python MCP process on a
// listener bound before connecting to WhatsApp, so a second bridge stops
// before it can share the session.
func startRESTServer(listener net.Listener, client *whatsmeow.Client, messageStore *MessageStore, port int, authToken string) {
	mux := newRESTMux(client, messageStore, port, authToken, os.Getenv("WHATSAPP_MEDIA_ROOT"))

	fmt.Printf("Starting REST API server on %s...\n", listener.Addr())
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      100 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	// Run server in a goroutine so it doesn't block
	go func() {
		if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
			fmt.Printf("REST API server error: %v\n", err)
		}
	}()
}

// newRESTMux registers the REST API handlers. Every /api/ route requires the
// bearer token, a local origin and a size-limited JSON body.
func newRESTMux(client *whatsmeow.Client, messageStore *MessageStore, port int, authToken, mediaRoot string) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"ok": true, "connected": client.IsConnected()})
	})

	// Handler for sending messages
	mux.HandleFunc("/api/send", func(w http.ResponseWriter, r *http.Request) {
		if !validateJSONRequest(w, r, port, authToken) {
			return
		}

		// Parse the request body
		var req SendMessageRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.Recipient == "" {
			http.Error(w, "Recipient is required", http.StatusBadRequest)
			return
		}

		if req.Message == "" && req.MediaPath == "" {
			http.Error(w, "Message or media path is required", http.StatusBadRequest)
			return
		}

		if req.MediaPath != "" {
			safePath, err := validateMediaPath(req.MediaPath, mediaRoot)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			req.MediaPath = safePath
		}

		var contextInfo *waProto.ContextInfo
		if req.QuotedMessageID != "" {
			if req.MediaPath != "" || req.Message == "" {
				writeJSONError(w, http.StatusBadRequest, "A reply needs message text and cannot carry media")
				return
			}
			if !isValidMessageID(req.QuotedMessageID) {
				writeJSONError(w, http.StatusBadRequest, "Invalid quoted message ID")
				return
			}
			chat, err := parseRecipientJID(req.Recipient)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "Invalid recipient")
				return
			}
			chat = chat.ToNonAD()
			sender, content, _, ok := lookupReference(r.Context(), w, client, messageStore, chat, req.QuotedMessageID)
			if !ok {
				return
			}
			contextInfo = quotedContextInfo(req.QuotedMessageID, sender, content)
		}

		fmt.Printf("Received WhatsApp send request (media=%t, reply=%t)\n", req.MediaPath != "", contextInfo != nil)

		// Send the message
		success, message := sendWhatsAppMessage(client, req.Recipient, req.Message, req.MediaPath, contextInfo)
		fmt.Println("WhatsApp send completed", success)
		writeSendResult(w, success, message)
	})

	// Handler for reacting to a stored message
	mux.HandleFunc("/api/react", func(w http.ResponseWriter, r *http.Request) {
		if !validateJSONRequest(w, r, port, authToken) {
			return
		}
		var req ReactionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "Invalid request format")
			return
		}
		chat, err := parseChatJID(req.ChatJID)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !isValidMessageID(req.MessageID) {
			writeJSONError(w, http.StatusBadRequest, "Invalid message ID")
			return
		}
		if req.Emoji == nil {
			writeJSONError(w, http.StatusBadRequest, "emoji is required (an empty string removes the reaction)")
			return
		}
		if err := validateReaction(*req.Emoji); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		sender, _, _, ok := lookupReference(r.Context(), w, client, messageStore, chat, req.MessageID)
		if !ok {
			return
		}

		fmt.Printf("Received WhatsApp reaction request (remove=%t)\n", *req.Emoji == "")
		success, message := sendReaction(client, chat, sender, req.MessageID, *req.Emoji)
		fmt.Println("WhatsApp reaction completed", success)
		writeSendResult(w, success, message)
	})

	// Handler for sending read receipts
	mux.HandleFunc("/api/mark-read", func(w http.ResponseWriter, r *http.Request) {
		if !validateJSONRequest(w, r, port, authToken) {
			return
		}
		var req MarkReadRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "Invalid request format")
			return
		}
		chat, err := parseChatJID(req.ChatJID)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if len(req.MessageIDs) == 0 || len(req.MessageIDs) > maxMarkReadMessageIDs {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Provide between 1 and %d message IDs", maxMarkReadMessageIDs))
			return
		}
		seen := make(map[string]bool, len(req.MessageIDs))
		for _, messageID := range req.MessageIDs {
			if !isValidMessageID(messageID) || seen[messageID] {
				writeJSONError(w, http.StatusBadRequest, "Message IDs must be valid and unique")
				return
			}
			seen[messageID] = true
		}

		var sender types.JID
		for index, messageID := range req.MessageIDs {
			messageSender, _, isFromMe, ok := lookupReference(r.Context(), w, client, messageStore, chat, messageID)
			if !ok {
				return
			}
			if isFromMe {
				writeJSONError(w, http.StatusBadRequest, "Your own messages cannot be marked as read")
				return
			}
			if index > 0 && messageSender != sender {
				writeJSONError(w, http.StatusBadRequest, "All messages must come from the same sender; call once per sender")
				return
			}
			sender = messageSender
		}

		fmt.Printf("Received WhatsApp mark-read request (count=%d)\n", len(req.MessageIDs))
		success, message := markMessagesRead(client, chat, sender, req.MessageIDs)
		fmt.Println("WhatsApp mark-read completed", success)
		writeSendResult(w, success, message)
	})

	// Handler for connection diagnostics
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		if !validateJSONRequest(w, r, port, authToken) {
			return
		}
		var req struct{}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "Invalid request format")
			return
		}
		status := StatusResponse{
			Connected: client.IsConnected(),
			LoggedIn:  client.IsLoggedIn(),
		}
		if ownJID := client.Store.GetJID(); !ownJID.IsEmpty() {
			status.Paired = true
			status.OwnJID = ownJID.ToNonAD().String()
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(status)
	})

	// Handler for downloading media
	mux.HandleFunc("/api/download", func(w http.ResponseWriter, r *http.Request) {
		if !validateJSONRequest(w, r, port, authToken) {
			return
		}

		// Parse the request body
		var req DownloadMediaRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request format", http.StatusBadRequest)
			return
		}

		// Validate request
		if req.MessageID == "" || req.ChatJID == "" {
			http.Error(w, "Message ID and Chat JID are required", http.StatusBadRequest)
			return
		}

		// Download the media
		success, mediaType, filename, path, err := downloadMedia(client, messageStore, req.MessageID, req.ChatJID)

		// Set response headers
		w.Header().Set("Content-Type", "application/json")

		// Handle download result
		if !success || err != nil {
			errMsg := "Unknown error"
			if err != nil {
				errMsg = err.Error()
			}

			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(DownloadMediaResponse{
				Success: false,
				Message: fmt.Sprintf("Failed to download media: %s", errMsg),
			})
			return
		}

		// Send successful response
		json.NewEncoder(w).Encode(DownloadMediaResponse{
			Success:  true,
			Message:  fmt.Sprintf("Successfully downloaded %s media", mediaType),
			Filename: filename,
			Path:     path,
		})
	})

	return mux
}

const restPort = 8081

func main() {
	// A scheduled task cannot set environment variables: read them from
	// bridge.env in the working directory when present.
	if err := loadEnvFile("bridge.env"); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to read bridge.env: %v\n", err)
		os.Exit(1)
	}

	// A bridge started without a console (Windows scheduled task) logs to a file.
	if logFile := os.Getenv("WHATSAPP_LOG_FILE"); logFile != "" {
		rotateLogFile(logFile, maxLogFileBytes)
		if f, err := os.OpenFile(logFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600); err == nil {
			os.Stdout = f
			os.Stderr = f
			debug.SetCrashOutput(f, debug.CrashOptions{})
		}
		// A log file may be read by an AI agent: keep third-party text out of it.
		logMessageText = false
	}

	// Set up logger
	colors := os.Getenv("WHATSAPP_LOG_FILE") == ""
	logger := waLog.Stdout("Client", "INFO", colors)
	// Without a valid token the bridge still runs (for example to re-link by QR code by
	// hand), but serves no API. With one, the port is bound before connecting, so a second
	// bridge stops before it can share the WhatsApp session.
	var listener net.Listener
	authToken, err := loadAuthToken(os.Getenv("WHATSAPP_AUTH_TOKEN_FILE"))
	if err != nil {
		logger.Warnf("REST API disabled: %v", err)
	} else if listener, err = net.Listen("tcp", restServerAddress(restPort)); err != nil {
		logger.Errorf("Another bridge or program already uses port %d: %v", restPort, err)
		os.Exit(1)
	}
	logger.Infof("Starting WhatsApp client...")

	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", colors)

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll("store", 0700); err != nil {
		logger.Errorf("Failed to create store directory: %v", err)
		return
	}
	if err := os.Chmod("store", 0700); err != nil {
		logger.Errorf("Failed to secure store directory: %v", err)
		return
	}

	container, err := sqlstore.New(context.Background(), "sqlite3", "file:store/whatsapp.db?_foreign_keys=on", dbLog)
	if err != nil {
		logger.Errorf("Failed to connect to database: %v", err)
		return
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			logger.Errorf("Failed to get device: %v", err)
			return
		}
	}
	if err := os.Chmod("store/whatsapp.db", 0600); err != nil {
		logger.Errorf("Failed to secure WhatsApp session database: %v", err)
		return
	}

	// Give the linked device a recognizable name in WhatsApp.
	// This is included in the pairing payload for a new device only.
	if deviceStore.ID == nil {
		whatsmeowStore.DeviceProps.Os = proto.String("WhatsApp MCP")
		whatsmeowStore.DeviceProps.PlatformType = waProto.DeviceProps_DESKTOP.Enum()
	}

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		logger.Errorf("Failed to create WhatsApp client")
		return
	}

	// Initialize message store
	messageStore, err := NewMessageStore()
	if err != nil {
		logger.Errorf("Failed to initialize message store: %v", err)
		return
	}
	defer messageStore.Close()

	var clientOutdated atomic.Bool

	// Setup event handling for messages and history sync
	client.AddEventHandler(func(evt interface{}) {
		switch v := evt.(type) {
		case *events.Message:
			// Process regular messages
			handleMessage(client, messageStore, v, logger)

		case *events.HistorySync:
			// Process history sync events
			handleHistorySync(client, messageStore, v, logger)

		case *events.Connected:
			logger.Infof("Connected to WhatsApp")

		case *events.LoggedOut:
			logger.Warnf("Device logged out, please scan QR code to log in again")
			if os.Getenv("WHATSAPP_PAIRING_REQUEST_FILE") != "" {
				// Unattended: forget the dead session, then stop, so the next start reports
				// "not linked" and install.ps1 -Phone can pair again. whatsmeow deletes it too,
				// but concurrently with this event: delete it here before exiting.
				if err := client.Store.Delete(context.Background()); err != nil {
					logger.Errorf("Failed to forget the logged-out session: %v", err)
				}
				os.Exit(1)
			}

		case *events.ClientOutdated:
			// whatsmeow does not reconnect after a 405. launchd restarts the
			// bridge, which fetches the current version at startup.
			clientOutdated.Store(true)
			go func() {
				time.Sleep(outdatedRestartDelay(fetchLatestClientVersion))
				logger.Warnf("Restarting after WhatsApp refused version %s", whatsmeowStore.GetWAVersion().String())
				os.Exit(1)
			}()
		}
	})

	// Unattended install (Windows task): a pairing request is a phone number to pair
	// with; without one, an unlinked bridge stops at once instead of polling WhatsApp.
	pairRequestFile := os.Getenv("WHATSAPP_PAIRING_REQUEST_FILE")
	pairPhone := readPairingRequest(pairRequestFile)
	if pairRequestFile != "" && client.Store.ID != nil && pairPhone != "" {
		writePairingCode(os.Getenv("WHATSAPP_PAIRING_CODE_FILE"), "ALREADY_LINKED")
	}
	if pairRequestFile != "" && client.Store.ID == nil && pairPhone == "" {
		logger.Infof("WhatsApp is not linked: run install.ps1 -Phone <number> to get a pairing code")
		return
	}

	// Connect with WhatsApp's current version, not the one built into whatsmeow.
	if err := useLatestClientVersion(fetchLatestClientVersion); err != nil {
		logger.Warnf("Failed to fetch the current WhatsApp version: %v", err)
	}

	// Create channel to track connection success
	connected := make(chan bool, 1)

	// Connect to WhatsApp
	if client.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, _ := client.GetQRChannel(context.Background())
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}

		// Pair by phone number when a pairing request file names one,
		// otherwise print QR codes to scan.
		pairRequested := false
		for evt := range qrChan {
			if evt.Event == "code" && pairPhone != "" {
				if !pairRequested {
					pairRequested = true
					code, err := client.PairPhone(context.Background(), pairPhone, true, whatsmeow.PairClientChrome, pairingDisplayName())
					if err != nil {
						logger.Errorf("Failed to get a pairing code: %v", err)
						writePairingCode(os.Getenv("WHATSAPP_PAIRING_CODE_FILE"), "ERROR: "+err.Error())
						return
					}
					if logMessageText {
						fmt.Printf("\nPairing code: %s\n", code)
					}
					writePairingCode(os.Getenv("WHATSAPP_PAIRING_CODE_FILE"), code)
				}
			} else if evt.Event == "code" {
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
			} else if evt.Event == "success" {
				connected <- true
				break
			}
		}

		// Wait for connection
		select {
		case <-connected:
			fmt.Println("\nSuccessfully connected and authenticated!")
		case <-time.After(3 * time.Minute):
			logger.Errorf("Timeout waiting for QR code scan")
			return
		}
	} else {
		// Already logged in, just connect
		err = client.Connect()
		if err != nil {
			logger.Errorf("Failed to connect: %v", err)
			return
		}
		connected <- true
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !client.IsConnected() && !clientOutdated.Load() {
		logger.Errorf("Failed to establish stable connection")
		return
	}

	fmt.Println("\n✓ Connected to WhatsApp! Type 'help' for commands.")

	// Start REST API server
	if listener != nil {
		startRESTServer(listener, client, messageStore, restPort, authToken)
	}

	// Create a channel to keep the main goroutine alive
	exitChan := make(chan os.Signal, 1)
	signal.Notify(exitChan, syscall.SIGINT, syscall.SIGTERM)

	fmt.Println("REST server is running. Press Ctrl+C to disconnect and exit.")

	// Wait for termination signal
	<-exitChan

	fmt.Println("Disconnecting...")
	// Disconnect client
	client.Disconnect()
}

const (
	clientVersionFetchTimeout = 15 * time.Second
	refusedVersionRetryDelay  = 5 * time.Minute
)

type clientVersionFetcher func(context.Context) (*whatsmeowStore.WAVersionContainer, error)

func fetchLatestClientVersion(ctx context.Context) (*whatsmeowStore.WAVersionContainer, error) {
	return whatsmeow.GetLatestVersion(ctx, nil)
}

func useLatestClientVersion(fetch clientVersionFetcher) error {
	ctx, cancel := context.WithTimeout(context.Background(), clientVersionFetchTimeout)
	defer cancel()
	latest, err := fetch(ctx)
	if err != nil {
		return err
	}
	whatsmeowStore.SetWAVersion(*latest)
	return nil
}

// outdatedRestartDelay returns how long to wait before restarting after a 405:
// no wait when another version is available, otherwise enough to keep a refused
// version from turning into a stream of login attempts.
func outdatedRestartDelay(fetch clientVersionFetcher) time.Duration {
	ctx, cancel := context.WithTimeout(context.Background(), clientVersionFetchTimeout)
	defer cancel()
	latest, err := fetch(ctx)
	if err == nil && *latest != whatsmeowStore.GetWAVersion() {
		return 0
	}
	return refusedVersionRetryDelay
}

// GetChatName determines the appropriate name for a chat based on JID and other info
func GetChatName(client *whatsmeow.Client, messageStore *MessageStore, jid types.JID, chatJID string, conversation interface{}, sender string, logger waLog.Logger) string {
	// First, check if chat already exists in database with a name
	var existingName string
	err := messageStore.db.QueryRow("SELECT name FROM chats WHERE jid = ?", chatJID).Scan(&existingName)
	if err == nil && existingName != "" {
		// Chat exists with a name, use that
		logger.Infof("Using existing chat name for %s: %s", chatJID, loggedText(existingName))
		return existingName
	}

	// Need to determine chat name
	var name string

	if jid.Server == "g.us" {
		// This is a group chat
		logger.Infof("Getting name for group: %s", chatJID)

		// Use conversation data if provided (from history sync)
		if conversation != nil {
			// Extract name from conversation if available
			// This uses type assertions to handle different possible types
			var displayName, convName *string
			// Try to extract the fields we care about regardless of the exact type
			v := reflect.ValueOf(conversation)
			if v.Kind() == reflect.Ptr && !v.IsNil() {
				v = v.Elem()

				// Try to find DisplayName field
				if displayNameField := v.FieldByName("DisplayName"); displayNameField.IsValid() && displayNameField.Kind() == reflect.Ptr && !displayNameField.IsNil() {
					dn := displayNameField.Elem().String()
					displayName = &dn
				}

				// Try to find Name field
				if nameField := v.FieldByName("Name"); nameField.IsValid() && nameField.Kind() == reflect.Ptr && !nameField.IsNil() {
					n := nameField.Elem().String()
					convName = &n
				}
			}

			// Use the name we found
			if displayName != nil && *displayName != "" {
				name = *displayName
			} else if convName != nil && *convName != "" {
				name = *convName
			}
		}

		// If we didn't get a name, try group info
		if name == "" {
			groupInfo, err := client.GetGroupInfo(context.Background(), jid)
			if err == nil && groupInfo.Name != "" {
				name = groupInfo.Name
			} else {
				// Fallback name for groups
				name = fmt.Sprintf("Group %s", jid.User)
			}
		}

		logger.Infof("Using group name: %s", loggedText(name))
	} else {
		// This is an individual contact
		logger.Infof("Getting name for contact: %s", chatJID)

		// Just use contact info (full name)
		contact, err := client.Store.Contacts.GetContact(context.Background(), jid)
		if err == nil && contact.FullName != "" {
			name = contact.FullName
		} else if sender != "" {
			// Fallback to sender
			name = sender
		} else {
			// Last fallback to JID
			name = jid.User
		}

		logger.Infof("Using contact name: %s", loggedText(name))
	}

	return name
}

// Handle history sync events
func handleHistorySync(client *whatsmeow.Client, messageStore *MessageStore, historySync *events.HistorySync, logger waLog.Logger) {
	fmt.Printf("Received history sync event with %d conversations\n", len(historySync.Data.Conversations))

	syncedCount := 0
	for _, conversation := range historySync.Data.Conversations {
		// Parse JID from the conversation
		if conversation.ID == nil {
			continue
		}

		chatJID := *conversation.ID

		// Try to parse the JID
		jid, err := types.ParseJID(chatJID)
		if err != nil {
			logger.Warnf("Failed to parse JID %s: %v", chatJID, err)
			continue
		}

		// Get appropriate chat name by passing the history sync conversation directly
		name := GetChatName(client, messageStore, jid, chatJID, conversation, "", logger)

		// Process messages
		messages := conversation.Messages
		if len(messages) > 0 {
			// Update chat with latest message timestamp
			latestMsg := messages[0]
			if latestMsg == nil || latestMsg.Message == nil {
				continue
			}

			// Get timestamp from message info
			timestamp := time.Time{}
			if ts := latestMsg.Message.GetMessageTimestamp(); ts != 0 {
				timestamp = time.Unix(int64(ts), 0)
			} else {
				continue
			}

			messageStore.StoreChat(chatJID, name, timestamp)

			// Store messages
			for _, msg := range messages {
				if msg == nil || msg.Message == nil {
					continue
				}

				// Extract text content
				var content string
				if msg.Message.Message != nil {
					if conv := msg.Message.Message.GetConversation(); conv != "" {
						content = conv
					} else if ext := msg.Message.Message.GetExtendedTextMessage(); ext != nil {
						content = ext.GetText()
					}
				}

				// Extract media info
				var mediaType, filename, url string
				var mediaKey, fileSHA256, fileEncSHA256 []byte
				var fileLength uint64

				if msg.Message.Message != nil {
					mediaType, filename, url, mediaKey, fileSHA256, fileEncSHA256, fileLength = extractMediaInfo(msg.Message.Message)
				}

				// Log the message content for debugging
				logger.Infof("Message content: %v, Media Type: %v", loggedText(content), mediaType)

				// Skip messages with no content and no media
				if content == "" && mediaType == "" {
					continue
				}

				// Determine sender
				var sender string
				isFromMe := false
				if msg.Message.Key != nil {
					if msg.Message.Key.FromMe != nil {
						isFromMe = *msg.Message.Key.FromMe
					}
					if !isFromMe && msg.Message.Key.Participant != nil && *msg.Message.Key.Participant != "" {
						sender = *msg.Message.Key.Participant
					} else if isFromMe {
						sender = client.Store.ID.User
					} else {
						sender = jid.User
					}
				} else {
					sender = jid.User
				}

				// Store message
				msgID := ""
				if msg.Message.Key != nil && msg.Message.Key.ID != nil {
					msgID = *msg.Message.Key.ID
				}

				// Get message timestamp
				timestamp := time.Time{}
				if ts := msg.Message.GetMessageTimestamp(); ts != 0 {
					timestamp = time.Unix(int64(ts), 0)
				} else {
					continue
				}

				err = messageStore.StoreMessage(
					msgID,
					chatJID,
					sender,
					content,
					timestamp,
					isFromMe,
					mediaType,
					filename,
					url,
					mediaKey,
					fileSHA256,
					fileEncSHA256,
					fileLength,
					false,
				)
				if err != nil {
					logger.Warnf("Failed to store history message: %v", err)
				} else {
					syncedCount++
					// Log successful message storage
					if mediaType != "" {
						logger.Infof("Stored message: [%s] %s -> %s: [%s: %s] %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, mediaType, filename, loggedText(content))
					} else {
						logger.Infof("Stored message: [%s] %s -> %s: %s",
							timestamp.Format("2006-01-02 15:04:05"), sender, chatJID, loggedText(content))
					}
				}
			}
		}
	}

	fmt.Printf("History sync complete. Stored %d messages.\n", syncedCount)
}

// Request history sync from the server
func requestHistorySync(client *whatsmeow.Client) {
	if client == nil {
		fmt.Println("Client is not initialized. Cannot request history sync.")
		return
	}

	if !client.IsConnected() {
		fmt.Println("Client is not connected. Please ensure you are connected to WhatsApp first.")
		return
	}

	if client.Store.ID == nil {
		fmt.Println("Client is not logged in. Please scan the QR code first.")
		return
	}

	// Build and send a history sync request
	historyMsg := client.BuildHistorySyncRequest(nil, 100)
	if historyMsg == nil {
		fmt.Println("Failed to build history sync request.")
		return
	}

	_, err := client.SendMessage(context.Background(), types.JID{
		Server: "s.whatsapp.net",
		User:   "status",
	}, historyMsg)

	if err != nil {
		fmt.Printf("Failed to request history sync: %v\n", err)
	} else {
		fmt.Println("History sync requested. Waiting for server response...")
	}
}

// analyzeOggOpus tries to extract duration and generate a simple waveform from an Ogg Opus file
func analyzeOggOpus(data []byte) (duration uint32, waveform []byte, err error) {
	// Try to detect if this is a valid Ogg file by checking for the "OggS" signature
	// at the beginning of the file
	if len(data) < 4 || string(data[0:4]) != "OggS" {
		return 0, nil, fmt.Errorf("not a valid Ogg file (missing OggS signature)")
	}

	// Parse Ogg pages to find the last page with a valid granule position
	var lastGranule uint64
	var sampleRate uint32 = 48000 // Default Opus sample rate
	var preSkip uint16 = 0
	var foundOpusHead bool

	// Scan through the file looking for Ogg pages
	for i := 0; i < len(data); {
		// Check if we have enough data to read Ogg page header
		if i+27 >= len(data) {
			break
		}

		// Verify Ogg page signature
		if string(data[i:i+4]) != "OggS" {
			// Skip until next potential page
			i++
			continue
		}

		// Extract header fields
		granulePos := binary.LittleEndian.Uint64(data[i+6 : i+14])
		pageSeqNum := binary.LittleEndian.Uint32(data[i+18 : i+22])
		numSegments := int(data[i+26])

		// Extract segment table
		if i+27+numSegments >= len(data) {
			break
		}
		segmentTable := data[i+27 : i+27+numSegments]

		// Calculate page size
		pageSize := 27 + numSegments
		for _, segLen := range segmentTable {
			pageSize += int(segLen)
		}

		// Check if we're looking at an OpusHead packet (should be in first few pages)
		if !foundOpusHead && pageSeqNum <= 1 {
			// Look for "OpusHead" marker in this page
			pageData := data[i : i+pageSize]
			headPos := bytes.Index(pageData, []byte("OpusHead"))
			if headPos >= 0 && headPos+12 < len(pageData) {
				// Found OpusHead, extract sample rate and pre-skip
				// OpusHead format: Magic(8) + Version(1) + Channels(1) + PreSkip(2) + SampleRate(4) + ...
				headPos += 8 // Skip "OpusHead" marker
				// PreSkip is 2 bytes at offset 10
				if headPos+12 <= len(pageData) {
					preSkip = binary.LittleEndian.Uint16(pageData[headPos+10 : headPos+12])
					sampleRate = binary.LittleEndian.Uint32(pageData[headPos+12 : headPos+16])
					foundOpusHead = true
					fmt.Printf("Found OpusHead: sampleRate=%d, preSkip=%d\n", sampleRate, preSkip)
				}
			}
		}

		// Keep track of last valid granule position
		if granulePos != 0 {
			lastGranule = granulePos
		}

		// Move to next page
		i += pageSize
	}

	if !foundOpusHead {
		fmt.Println("Warning: OpusHead not found, using default values")
	}

	// Calculate duration based on granule position
	if lastGranule > 0 {
		// Formula for duration: (lastGranule - preSkip) / sampleRate
		durationSeconds := float64(lastGranule-uint64(preSkip)) / float64(sampleRate)
		duration = uint32(math.Ceil(durationSeconds))
		fmt.Printf("Calculated Opus duration from granule: %f seconds (lastGranule=%d)\n",
			durationSeconds, lastGranule)
	} else {
		// Fallback to rough estimation if granule position not found
		fmt.Println("Warning: No valid granule position found, using estimation")
		durationEstimate := float64(len(data)) / 2000.0 // Very rough approximation
		duration = uint32(durationEstimate)
	}

	// Make sure we have a reasonable duration (at least 1 second, at most 300 seconds)
	if duration < 1 {
		duration = 1
	} else if duration > 300 {
		duration = 300
	}

	// Generate waveform
	waveform = placeholderWaveform(duration)

	fmt.Printf("Ogg Opus analysis: size=%d bytes, calculated duration=%d sec, waveform=%d bytes\n",
		len(data), duration, len(waveform))

	return duration, waveform, nil
}

// min returns the smaller of x or y
func min(x, y int) int {
	if x < y {
		return x
	}
	return y
}

// placeholderWaveform generates a synthetic waveform for WhatsApp voice messages
// that appears natural with some variability based on the duration
func placeholderWaveform(duration uint32) []byte {
	// WhatsApp expects a 64-byte waveform for voice messages
	const waveformLength = 64
	waveform := make([]byte, waveformLength)

	// Seed the random number generator for consistent results with the same duration
	rand.Seed(int64(duration))

	// Create a more natural looking waveform with some patterns and variability
	// rather than completely random values

	// Base amplitude and frequency - longer messages get faster frequency
	baseAmplitude := 35.0
	frequencyFactor := float64(min(int(duration), 120)) / 30.0

	for i := range waveform {
		// Position in the waveform (normalized 0-1)
		pos := float64(i) / float64(waveformLength)

		// Create a wave pattern with some randomness
		// Use multiple sine waves of different frequencies for more natural look
		val := baseAmplitude * math.Sin(pos*math.Pi*frequencyFactor*8)
		val += (baseAmplitude / 2) * math.Sin(pos*math.Pi*frequencyFactor*16)

		// Add some randomness to make it look more natural
		val += (rand.Float64() - 0.5) * 15

		// Add some fade-in and fade-out effects
		fadeInOut := math.Sin(pos * math.Pi)
		val = val * (0.7 + 0.3*fadeInOut)

		// Center around 50 (typical voice baseline)
		val = val + 50

		// Ensure values stay within WhatsApp's expected range (0-100)
		if val < 0 {
			val = 0
		} else if val > 100 {
			val = 100
		}

		waveform[i] = byte(val)
	}

	return waveform
}

// readPairingRequest returns the phone number written by the installer, or ""
// when the file is absent or empty.
func readPairingRequest(path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	// One request, one attempt: a leftover file must not prompt the phone at every start.
	os.Remove(path)
	return strings.TrimSpace(string(data))
}

// writePairingCode publishes the code for the installer to show the user.
func writePairingCode(path, code string) {
	if path == "" {
		return
	}
	if err := os.WriteFile(path, []byte(code+"\n"), 0600); err != nil {
		fmt.Printf("Failed to write pairing code file: %v\n", err)
	}
}

// pairingDisplayName follows WhatsApp's "Browser (OS)" format.
func pairingDisplayName() string {
	switch runtime.GOOS {
	case "windows":
		return "Chrome (Windows)"
	case "darwin":
		return "Chrome (Mac OS)"
	default:
		return "Chrome (Linux)"
	}
}

// loadEnvFile sets KEY=VALUE lines from path for keys not already set.
// A missing file is not an error.
func loadEnvFile(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("line without '=': %q", line)
		}
		key = strings.TrimSpace(key)
		if _, set := os.LookupEnv(key); !set {
			os.Setenv(key, strings.TrimSpace(value))
		}
	}
	return nil
}

const maxLogFileBytes = 10 << 20

// logMessageText is false when logs go to a file, so message text stays out of it.
var logMessageText = true

func loggedText(text string) string {
	if logMessageText {
		return text
	}
	return fmt.Sprintf("<%d characters>", utf8.RuneCountInString(text))
}

// rotateLogFile keeps one previous log once the file passes limit bytes.
func rotateLogFile(path string, limit int64) {
	if info, err := os.Stat(path); err == nil && info.Size() > limit {
		os.Rename(path, path+".1")
	}
}
