<p align="center">
  <img src="assets/seerri.png" width="180" alt="Seerri Logo" />
</p>

<h1 align="center">Seerri<br><br></h1>

<p align="center">
  <strong>The conversational bridge between your voice and your media library.</strong>
</p>

<p align="center">
  Control your media library with natural language — no browsing, no searching, no clicking.
</p>

<p align="center">
  Seerri (Seerr + Siri) lets you request or remove movies and TV shows using natural language. Just ask Siri, and Seerri handles the rest.
</p>

<p align="center">
  Powered by Google Gemini for intent extraction and designed for seamless iOS Shortcuts integration.
</p>

<p align="center">
  <sub>Inspired by <a href="https://github.com/omer182/OverseerAgent">OverseerAgent</a> • Fully vibecoded</sub>
</p>

---

## How it works

```
Prompt → Gemini → Seerr → request/remove
```

1. Send a natural-language prompt (e.g. "The last season of Breaking Bad")  
2. Gemini extracts structured intent (title, media type, seasons, optional year)  
3. Seerri searches Seerr and selects the best match  
4. Automatically requests or removes the media  

All matching and decision logic is handled by the application using real Seerr data — the LLM is only used for language understanding, not for determining results.

---

## Features

- **Talk to your media server** — request or remove movies and TV shows using natural language  
- **Siri-first experience** — fully integrates with iOS Shortcuts for seamless voice control  
- **Delete last request** — instantly remove the last request with "delete last request"  

- **Understands intent, not just keywords** — handles seasons, ordering (latest, first, second-to-last), next season, year disambiguation, and "this/current year" references
- **Accurate matching using real data** — all results are resolved against Seerr, not guessed  

- **No duplicates, no noise** — skips already requested or available media automatically  
- **Voice-ready responses** — optimized output so Siri can speak results clearly  

- **Model flexibility & verification** — switch Gemini models and confirm availability at startup  
- **Rate limit handling** — clear feedback when Gemini quota is exceeded  

- **Logging** — inspect activity anytime via `/logs`, with persistent file logging (30-day retention) 
- **Lightweight & self-hostable** — single binary, Docker-ready, low resource usage   

---

## API

- `POST /api/request` — request media using natural language. Add `"confirmIfUnsure": true` to the body to get numbered options back (`needsConfirmation: true`, `options: {"1. Title (year kind)": token}`) instead of a guess when the match is ambiguous  
- `POST /api/confirm` — `{"token": "..."}` requests the option chosen from `/api/request`'s `options`  
- `POST /api/delete` — remove media using natural language  
- `GET /health` — simple health check (`200 OK`)
- `GET /logs` — view recent application logs in your browser: [http://your-seerri:4000/logs](http://your-seerri:4000/logs)

---

## Environment variables

| Variable | Required | Default | Description |
|---|---|---|---|
| `SEERR_URL` | Yes | — | Base URL of your Seerr instance, e.g. `https://seerr.yourdomain.com` |
| `SEERR_API_KEY` | Yes | — | Seerr API key (Settings → General → API Key) |
| `LLM_API_KEY` | Yes | — | Google Gemini API key |
| `RADARR_DEFAULT_PROFILE_ID` | Yes | — | Radarr quality profile ID to use for movies |
| `SONARR_DEFAULT_PROFILE_ID` | Yes | — | Sonarr quality profile ID to use for TV shows |
| `LLM_MODEL` | No | `gemini-2.5-flash` | Gemini model name, e.g. `gemini-3.5-flash` |
| `LLM_FALLBACK_MODEL` | No | `gemini-3.5-flash-lite` | Model to use when `LLM_MODEL` times out, is overloaded (503) or rate-limited (429). It has its own free-tier quota. Set to `none` to disable |
| `PORT` | No | `4000` | Port the server listens on |
| `TZ` | No | `UTC` | Timezone for logs, e.g. `Europe/London` |
| `SEERR_LAST_REQUEST_DELETE_USER_ID` | No | — | Seerr user ID — scopes "delete last request" to only your requests. Find yours at `GET /api/v1/auth/me` or in any request response under `requestedBy.id` |
| `LOG_LEVEL` | No | `info` | Set to `debug` for verbose `[DEBUG]`-tagged logs (search results, request payloads, Seerr error bodies) |

## Finding your profile IDs for Radarr/Sonarr

You need profile IDs for requests. The easiest way to get them is via API.

### Radarr

```bash
curl -s http://your-radarr:7878/api/v3/qualityprofile \
  -H "X-Api-Key: YOUR_API_KEY" \
| python3 -c 'import sys, json; data=json.load(sys.stdin); [print("{} - {}".format(x["id"], x["name"])) for x in data]'
```

### Sonarr

```bash
curl -s http://your-sonarr:8989/api/v3/qualityprofile \
  -H "X-Api-Key: YOUR_API_KEY" \
| python3 -c 'import sys, json; data=json.load(sys.stdin); [print("{} - {}".format(x["id"], x["name"])) for x in data]'
```

> Replace `your-radarr` / `your-sonarr` and `YOUR_API_KEY` with your actual values.  

Use the `id` value in:

- `RADARR_DEFAULT_PROFILE_ID`
- `SONARR_DEFAULT_PROFILE_ID`

---

## Docker Compose

```yaml
services:
  seerri:
    image: daviddanko/seerri:latest
    container_name: seerri
    restart: unless-stopped
    ports:
      - "4000:4000"
    environment:
      - SEERR_URL=https://seerr.yourdomain.com
      - SEERR_API_KEY=seerr_api_key
      - LLM_API_KEY=your_gemini_api_key
      - LLM_MODEL=gemini-2.5-flash
      - RADARR_DEFAULT_PROFILE_ID=ID
      - SONARR_DEFAULT_PROFILE_ID=ID
      - PORT=4000
      - TZ=Europe/London
      # - SEERR_LAST_REQUEST_DELETE_USER_ID=1
      # - LOG_LEVEL=debug
    volumes:
      - /path/to/config/seerri:/logs
```

---

## Prompt examples

### Requests

- The Dark Knight  
- The Batman from 2022  
- Obsession from this year  
- The last Fast and Furious movie  
- The second Godfather movie  
- Breaking Bad season 3  
- The second and third season of Lost  
- All seasons of Friends  
- The last season of Rick and Morty  
- The next season of The Wire *(requests the season after the highest available)*
- The current season of Clarkson's Farm  

### Deletions

- Breaking Bad  
- The Dark Knight  
- The last request  

> Deletion is irreversible and removes all associated files from Sonarr/Radarr.

---

## Gemini API

Get a free API key at [aistudio.google.com](https://aistudio.google.com). The free tier is generally sufficient for personal use, especially with Gemini Flash models.

List available models on your account:
```bash
curl "https://generativelanguage.googleapis.com/v1beta/models" \
  -H "x-goog-api-key: YOUR_API_KEY"
```

---

## iOS Shortcuts

### Request Shortcut

Available on the following [link](https://www.icloud.com/shortcuts/499be50ac60e48f08252d33fb0908b0c).

![iOS Shortcut](assets/shortcut.png)

### Asking when unsure (optional)

To have Siri ask "Which one did you mean?" when the title is ambiguous (e.g. two shows called *Dark Matter*), extend the request Shortcut:

1. In **Get Contents of URL** (`/api/request`), add a JSON field `confirmIfUnsure` of type **Boolean** set to **true**.
2. **Get Dictionary Value** `options` in *Contents of URL*.
3. **If** *Dictionary Value* **has any value**:
   - **Choose from List** *Dictionary Value* (prompt: "Which one did you mean?")
   - **Get Dictionary Value** for *Chosen Item* in the `options` *Dictionary Value*
   - **Get Contents of URL** `POST .../api/confirm`, JSON field `token` = that *Dictionary Value*
   - **Get Dictionary Value** `message` → **Speak**
4. **Otherwise:** **Get Dictionary Value** `message` in the first *Contents of URL* → **Speak**.

When the match is certain, the request goes through immediately, as before.

### Delete Shortcut

The delete Shortcut is identical to the request one with two changes:

1. Change the question to `"What do you want to delete?"`
2. Change the URL from `.../api/request` to `.../api/delete`