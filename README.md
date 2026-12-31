# AI Assistant for Silo

A Silo plugin that adds an **AI Assistant** page to Silo's menu. It's a chat with Anthropic's **Claude** that can search your own library.

- **Recommendations from your library:** "something funny under 100 minutes", "a film like Inception", "an audiobook for a long drive".
- **What's new:** it knows what was recently added, plus your genres, ratings and watch progress.
- **Cards you can open:** titles the assistant names from your library show as posters under the answer, linking to the item page.
- **Web search (optional):** release dates, new seasons and news.
- **Works everywhere** the Silo web UI does, including the Apps section of Omniplay on phones and TVs.
- Each profile keeps its own chat history in the browser. **New chat** clears it.

## Install

1. Download the zip for your server from the [latest release](../../releases/latest). Most VPSes need `linux-amd64`.
2. In Silo, go to **Admin → Plugins → Upload Plugin** and upload the zip.
3. Open the plugin's settings:
   - **Claude API key:** create one at [console.anthropic.com](https://console.anthropic.com) → API keys. Anthropic bills usage separately from any Claude subscription.
   - **Model:** Sonnet 5.5 (recommended), Haiku 5.5 (cheapest) or Opus 5.5 (most capable). **Custom model ID** overrides this.
   - **Silo API key:** a key from an **admin** account (Settings → API keys). This lets the assistant read the library. Without it, the assistant answers from general knowledge only.
   - **Silo address:** defaults to `http://127.0.0.1:8080`. Change it if the plugin reaches Silo another way.
   - **Web search:** off by default. Anthropic charges per search.
   - **Who can use it:** everyone, or admins only.
   - **Extra instructions:** optional, e.g. "Only suggest family-friendly titles".
4. Open **AI Assistant** from the navigation menu.

## How it works

- The page sends the conversation to `POST …/ai-assistant/api/chat`. The plugin starts the work in the background and the page polls `GET …/api/job?id=`. Silo cuts plugin requests off after about 10 seconds, so the plugin can't wait for Claude inside one request.
- Claude gets four tools that call Silo's API v2 as the viewer's profile:
  - `search_library` uses `/api/v2/catalog` with search text, type, genre, years and sort.
  - `recently_added` uses `/api/v2/catalog?sort=-added_at`.
  - `get_item` uses `/api/v2/catalog/items/{id}`.
  - `list_genres` uses `/api/v2/catalog/filters`.
- Results are trimmed to the useful fields (no file versions or tracks) to keep token use low.
- Each user runs one reply at a time. Replies expire after 15 minutes. The plugin keeps no chat history on the server.

## Build

The plugin needs Go 1.26 and the Silo plugin SDK v0.36.0.

```bash
make test                              # vet, tests (incl. manifest validation)
make package                           # dist/silo-plugin-ai-linux-amd64.zip
make package GOOS=linux GOARCH=arm64   # for ARM servers
```

GitHub Actions builds the zips on every push. Pushing a `v*` tag attaches them to a release.

## Layout

```
main.go              SDK glue: settings, HTTP route adapter
manifest.json        capability, routes, settings form
assistant/claude.go  Claude Messages API client and tool loop
assistant/silo.go    Silo API v2 reads
assistant/handler.go page, chat/job API, tools, system prompt
assistant/index.html chat page (embedded)
```
