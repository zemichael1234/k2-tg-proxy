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

func main() {
	apiIDStr := "38950844"
	if apiIDStr == "" {
		fmt.Println("Error: TG_API_ID environment variable is missing.")
		return
	}
	apiID, err := strconv.Atoi(apiIDStr)
	if err != nil {
		fmt.Println("Error: TG_API_ID must be a valid integer.")
		return
	}

	apiHash := "170355e1d0af93895197ed736293784a"
	if apiHash == "" {
		fmt.Println("Error: TG_API_HASH environment variable is missing.")
		return
	}

	phone := "+251924414105"
	if phone == "" {
		fmt.Println("Error: TG_PHONE environment variable is missing.")
		return
	}

	// Hardcoded Private Channel ID (from -1004399715035)
	var targetChannelID int64 = 4399715035

	sessionStorage := &session.FileStorage{Path: "session.json"}
	client := telegram.NewClient(apiID, apiHash, telegram.Options{
		SessionStorage: sessionStorage,
	})

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	err = client.Run(ctx, func(ctx context.Context) error {
		flow := auth.NewFlow(
			auth.Constant(phone, "", auth.CodeAuthenticatorFunc(func(ctx context.Context, sentCode *tg.AuthSentCode) (string, error) {
				fmt.Print("Enter the code you received: ")
				var code string
				_, err := fmt.Scanln(&code)
				return code, err
			})),
			auth.SendCodeOptions{},
		)
		if err := flow.Run(ctx, client.Auth()); err != nil {
			return err
		}

		api := client.API()

		// Fetch dialogs with explicit OffsetPeer to avoid serialization error
		dialogs, err := api.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
			OffsetPeer: &tg.InputPeerEmpty{},
			Limit:      100,
		})
		if err != nil {
			return fmt.Errorf("failed to fetch dialogs: %w", err)
		}

		var resolvedChannel *tg.Channel
		var chats []tg.ChatClass

		switch d := dialogs.(type) {
		case *tg.MessagesDialogs:
			chats = d.Chats
		case *tg.MessagesDialogsSlice:
			chats = d.Chats
		}

		for _, chat := range chats {
			if ch, ok := chat.(*tg.Channel); ok && ch.ID == targetChannelID {
				resolvedChannel = ch
				break
			}
		}

		if resolvedChannel == nil {
			return fmt.Errorf("private channel ID %d not found in account's chats", targetChannelID)
		}

		// Construct Target Peer for the private channel
		targetPeer := &tg.InputPeerChannel{
			ChannelID:  resolvedChannel.ID,
			AccessHash: resolvedChannel.AccessHash,
		}

		u := uploader.NewUploader(api)
		d := downloader.NewDownloader()

		// POST /upload - Uploads file to private channel
		http.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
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

			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]interface{}{
				"status": "success",
				"id":     msgID,
			})
		})

		// GET /photo?id=1042 - Downloads file from channel by message ID
		http.HandleFunc("/photo", func(w http.ResponseWriter, r *http.Request) {
			idStr := r.URL.Query().Get("id")
			msgID, err := strconv.Atoi(idStr)
			if err != nil {
				http.Error(w, "Invalid or missing numeric 'id' parameter", http.StatusBadRequest)
				return
			}

			res, err := api.ChannelsGetMessages(r.Context(), &tg.ChannelsGetMessagesRequest{
				Channel: resolvedChannel.AsInput(),
				ID: []tg.InputMessageClass{
					&tg.InputMessageID{ID: msgID},
				},
			})
			if err != nil {
				http.Error(w, fmt.Sprintf("Failed to fetch message: %v", err), http.StatusInternalServerError)
				return
			}

			var msg *tg.Message
			switch r := res.(type) {
			case *tg.MessagesMessages:
				if len(r.Messages) > 0 {
					msg, _ = r.Messages[0].(*tg.Message)
				}
			case *tg.MessagesMessagesSlice:
				if len(r.Messages) > 0 {
					msg, _ = r.Messages[0].(*tg.Message)
				}
			case *tg.MessagesChannelMessages:
				if len(r.Messages) > 0 {
					msg, _ = r.Messages[0].(*tg.Message)
				}
			}

			if msg == nil {
				http.Error(w, "Media not found for given ID", http.StatusNotFound)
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

		server := &http.Server{Addr: ":8080"}
		go func() {
			<-ctx.Done()
			server.Shutdown(context.Background())
		}()

		fmt.Println("K2 DB Storage API running on http://localhost:8080")
		if err := server.ListenAndServe(); err != http.ErrServerClosed {
			return err
		}

		return nil
	})

	if err != nil {
		fmt.Printf("Runtime error: %v\n", err)
	}
}
