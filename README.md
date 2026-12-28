# k2-tg-proxy

HTTP-to-Telegram MTProto upload bridge built in Go with `gotd/td`, designed to sit behind a Cloudflare Worker proxy and store uploaded files as channel documents.

## Architecture
- **Client / Edge Proxy (e.g., Cloudflare Worker):** Receives incoming uploads and forwards requests to this service.
- **Go Service (`main.go`):** Exposes `POST /upload`, streams multipart files via `gotd`'s uploader, resolves the target channel, posts the document with `MessagesSendMedia`, and returns `telegram_msg_id`.
- **Storage Backend:** Telegram channel messages (object/blob upload bridge, not a database engine or indexed query store).

## Configuration
Set via environment variables before running:
- `TG_API_ID` — Telegram API ID (integer)
- `TG_API_HASH` — Telegram API hash
- `TG_CHANNEL_ID` — Target channel ID (64-bit integer)
- `PORT` — HTTP listen port (default: `8080`)

> **Note:** Requires a Cloudflare Worker (or compatible proxy) in front of the service to handle edge routing and request forwarding.

## Run
```bash
go run main.go
