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

func main() {
	apiIDStr := getEnvOrDefault("TG_API_ID", "your fallback api id")
	apiID, err := strconv.Atoi(apiIDStr)
	if err != nil {
		fmt.Println("Error: TG_API_ID must be a valid integer.")
		return
	}

	apiHash := getEnvOrDefault("TG_API_HASH", "your fallback api hash")

	channelIDStr := getEnvOrDefault("TG_CHANNEL_ID", "default channel")
	targetChannelID, err := strconv.ParseInt(channelIDStr, 10, 64)
	if err != nil {
		fmt.Println("Error: TG_CHANNEL_ID must be a valid 64-bit integer.")
		return
	}

	port := getEnvOrDefault("PORT", "8080")

	sessionStorage := &session.FileStorage{Path: "session.json"}
	client := telegram.NewClient(apiID, apiHash, telegram.Options{
		SessionStorage: sessionStorage,
	})

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	err = client.Run(ctx, func(ctx context.Context) error {
		api := client.API()
		u := uploader.NewUploader(api)

		mux := http.NewServeMux()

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

			msgID := extractMsgID(updates)

			// Return telegram_msg_id back to Cloudflare Worker proxy
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status":          "success",
				"telegram_msg_id": msgID,
			})
		})

		server := &http.Server{
			Addr:              ":" + port,
			Handler:           mux,
			ReadHeaderTimeout: 5 * time.Second,
			IdleTimeout:       120 * time.Second,
		}

		go func() {
			fmt.Printf("K2 Storage Service running on port %s\n", port)
			_ = server.ListenAndServe()
		}()

		<-ctx.Done()
		return nil
	})

	if err != nil {
		fmt.Printf("Runtime error: %v\n", err)
	}
}
