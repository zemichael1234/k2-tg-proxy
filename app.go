package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"math/big"
	"mime"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/uploader"
	"github.com/gotd/td/tg"
)

func generateRandomID() int64 {
	n, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	return n.Int64()
}

func extractMsgID(u tg.UpdatesClass) int {
	switch u := u.(type) {
	case *tg.Updates:
		for _, upd := range u.Updates {
			switch upd := upd.(type) {
			case *tg.UpdateNewMessage:
				return upd.Message.GetID()
			case *tg.UpdateNewChannelMessage:
				return upd.Message.GetID()
			}
		}
	case *tg.UpdateShortSentMessage:
		return u.ID
	}
	return 0
}

func getEnvOrDefault(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

// Helper to safely extract chats from gotd interface return type
func extractChats(dialogs tg.MessagesDialogsClass) []tg.ChatClass {
	switch d := dialogs.(type) {
	case *tg.MessagesDialogs:
		return d.Chats
	case *tg.MessagesDialogsSlice:
		return d.Chats
	default:
		return nil
	}
}

// Helper to safely extract messages from gotd interface return type
func extractMessages(res tg.MessagesMessagesClass) []tg.MessageClass {
	switch m := res.(type) {
	case *tg.MessagesMessages:
		return m.Messages
	case *tg.MessagesMessagesSlice:
		return m.Messages
	case *tg.MessagesChannelMessages:
		return m.Messages
	default:
		return nil
	}
}

func main() {
	apiIDStr := getEnvOrDefault("TG_API_ID", "38950844")
	apiID, err := strconv.Atoi(apiIDStr)
	if err != nil {
		fmt.Println("Error: TG_API_ID must be a valid integer.")
		return
	}

	apiHash := getEnvOrDefault("TG_API_HASH", "170355e1d0af93895197ed736293784a")
	phone := getEnvOrDefault("TG_PHONE", "+251924414105")

	channelIDStr := getEnvOrDefault("TG_CHANNEL_ID", "4399715035")
	targetChannelID, err := strconv.ParseInt(channelIDStr, 10, 64)
	if err != nil {
		fmt.Println("Error: TG_CHANNEL_ID must be a valid 64-bit integer.")
		return
	}

	port := getEnvOrDefault("PORT", "8080")

	// Channel to receive OTP code asynchronously via HTTP
	codeChan := make(chan string, 1)

	sessionStorage := &session.FileStorage{Path: "session.json"}
	client := telegram.NewClient(apiID, apiHash, telegram.Options{
		SessionStorage: sessionStorage,
	})

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	err = client.Run(ctx, func(ctx context.Context) error {
		api := client.API()
		u := uploader.NewUploader(api)
		d := downloader.NewDownloader()

		mux := http.NewServeMux()

		// 1. Web UI for entering OTP Code or uploading files
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `
				<!DOCTYPE html>
				<html>
				<head><title>K2 DB Control Panel</title></head>
				<body style="font-family: sans-serif; padding: 20px;">
					<h2>1. Telegram Authentication</h2>
					<p>If prompted, enter the OTP code sent to your Telegram account:</p>
					<form action="/submit-code" method="POST">
						<input type="text" name="code" placeholder="Enter Telegram Code" required />
						<button type="submit">Submit Code</button>
					</form>
					<hr/>
					<h2>2. Upload File</h2>
					<form action="/upload" method="POST" enctype="multipart/form-data">
						<input type="file" name="file" required />
						<button type="submit">Upload to K2 DB</button>
					</form>
				</body>
				</html>
			`)
		})

		// 2. HTTP Endpoint to receive the OTP code
		mux.HandleFunc("/submit-code", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}
			code := r.FormValue("code")
			if code == "" {
				http.Error(w, "Missing code parameter", http.StatusBadRequest)
				return
			}

			select {
			case codeChan <- code:
				fmt.Fprint(w, "Code received successfully! Processing authentication...")
			default:
				fmt.Fprint(w, "Code already submitted or auth not currently waiting for a code.")
			}
		})

		// POST /upload
		mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
				return
			}

			file, header, err := r.FormFile("file")
			if err != nil {
				http.Error(w, "Failed to parse file from request", http.StatusBadRequest)
				return
			}
			defer file.Close()

			uploadedFile, err := u.FromReader(r.Context(), header.Filename, file)
			if err != nil {
				http.Error(w, fmt.Sprintf("Telegram upload error: %v", err), http.StatusInternalServerError)
				return
			}

			mimeType := mime.TypeByExtension(filepath.Ext(header.Filename))
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}

			// Retrieve target peer
			dialogs, err := api.MessagesGetDialogs(r.Context(), &tg.MessagesGetDialogsRequest{
				OffsetPeer: &tg.InputPeerEmpty{},
				Limit:      100,
			})
			if err != nil {
				http.Error(w, fmt.Sprintf("Failed to fetch dialogs: %v", err), http.StatusInternalServerError)
				return
			}

			var resolvedChannel *tg.Channel
			for _, chat := range extractChats(dialogs) {
				if ch, ok := chat.(*tg.Channel); ok && ch.ID == targetChannelID {
					resolvedChannel = ch
					break
				}
			}

			if resolvedChannel == nil {
				http.Error(w, "Target channel not found in account dialogs", http.StatusInternalServerError)
				return
			}

			targetPeer := &tg.InputPeerChannel{
				ChannelID:  resolvedChannel.ID,
				AccessHash: resolvedChannel.AccessHash,
			}

			updates, err := api.MessagesSendMedia(r.Context(), &tg.MessagesSendMediaRequest{
				Peer:     targetPeer,
				RandomID: generateRandomID(),
				Media: &tg.InputMediaUploadedDocument{
					File:     uploadedFile,
					MimeType: mimeType,
					Attributes: []tg.DocumentAttributeClass{
						&tg.DocumentAttributeFilename{FileName: header.Filename},
					},
				},
			})
			if err != nil {
				http.Error(w, fmt.Sprintf("Telegram send media error: %v", err), http.StatusInternalServerError)
				return
			}

			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status":     "success",
				"id":         extractMsgID(updates),
				"identifier": "render_server",
			})
		})

		// GET /photo?id=1042
		mux.HandleFunc("/photo", func(w http.ResponseWriter, r *http.Request) {
			idStr := r.URL.Query().Get("id")
			msgID, err := strconv.Atoi(idStr)
			if err != nil {
				http.Error(w, "Invalid or missing numeric 'id' parameter", http.StatusBadRequest)
				return
			}

			dialogs, err := api.MessagesGetDialogs(r.Context(), &tg.MessagesGetDialogsRequest{
				OffsetPeer: &tg.InputPeerEmpty{},
				Limit:      100,
			})
			if err != nil {
				http.Error(w, fmt.Sprintf("Failed to fetch channel info: %v", err), http.StatusInternalServerError)
				return
			}

			var resolvedChannel *tg.Channel
			for _, chat := range extractChats(dialogs) {
				if ch, ok := chat.(*tg.Channel); ok && ch.ID == targetChannelID {
					resolvedChannel = ch
					break
				}
			}

			if resolvedChannel == nil {
				http.Error(w, "Private channel not found", http.StatusNotFound)
				return
			}

			res, err := api.ChannelsGetMessages(r.Context(), &tg.ChannelsGetMessagesRequest{
				Channel: resolvedChannel.AsInput(),
				ID:      []tg.InputMessageClass{&tg.InputMessageID{ID: msgID}},
			})
			if err != nil {
				http.Error(w, fmt.Sprintf("Failed to fetch message: %v", err), http.StatusInternalServerError)
				return
			}

			messages := extractMessages(res)
			if len(messages) == 0 {
				http.Error(w, "Media not found for given ID", http.StatusNotFound)
				return
			}

			msg, ok := messages[0].(*tg.Message)
			if !ok || msg == nil {
				http.Error(w, "Invalid message format", http.StatusNotFound)
				return
			}

			switch media := msg.Media.(type) {
			case *tg.MessageMediaDocument:
				doc, ok := media.Document.AsNotEmpty()
				if !ok {
					http.Error(w, "Empty document", http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", doc.MimeType)
				_, err = d.Download(api, doc.AsInputDocumentFileLocation("")).Stream(r.Context(), w)

			case *tg.MessageMediaPhoto:
				photo, ok := media.Photo.AsNotEmpty()
				if !ok {
					http.Error(w, "Empty photo", http.StatusInternalServerError)
					return
				}

				thumbSize := ""
				if len(photo.Sizes) > 0 {
					switch sz := photo.Sizes[len(photo.Sizes)-1].(type) {
					case *tg.PhotoSize:
						thumbSize = sz.Type
					case *tg.PhotoSizeProgressive:
						thumbSize = sz.Type
					case *tg.PhotoCachedSize:
						thumbSize = sz.Type
					}
				}

				w.Header().Set("Content-Type", "image/jpeg")
				_, err = d.Download(api, photo.AsInputPhotoFileLocation(thumbSize)).Stream(r.Context(), w)

			default:
				http.Error(w, "Message does not contain media", http.StatusBadRequest)
				return
			}

			if err != nil {
				fmt.Printf("Stream error: %v\n", err)
			}
		})

		// Start HTTP server in a non-blocking goroutine so Render's health checks pass immediately
		server := &http.Server{
			Addr:              ":" + port,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       120 * time.Second,
		}

		go func() {
			fmt.Printf("K2 DB Storage API running on http://0.0.0.0:%s\n", port)
			if err := server.ListenAndServe(); err != http.ErrServerClosed {
				fmt.Printf("HTTP server error: %v\n", err)
			}
		}()

		defer server.Shutdown(context.Background())

		// Handle Auth Flow asynchronously via codeChan
		flow := auth.NewFlow(
			auth.Constant(phone, "", auth.CodeAuthenticatorFunc(func(authCtx context.Context, sentCode *tg.AuthSentCode) (string, error) {
				fmt.Println("--> Telegram requested authentication code. Waiting for input at http://<your-render-url>/")
				select {
				case code := <-codeChan:
					return code, nil
				case <-authCtx.Done():
					return "", authCtx.Err()
				}
			})),
			auth.SendCodeOptions{},
		)

		if err := flow.Run(ctx, client.Auth()); err != nil {
			return fmt.Errorf("auth flow error: %w", err)
		}

		fmt.Println("Telegram client successfully authenticated and running.")
		<-ctx.Done()
		return nil
	})

	if err != nil {
		fmt.Printf("Runtime error: %v\n", err)
	}
}
