# Ivme

Local AI that runs on any PC. Ivme looks at your hardware, suggests models that will actually run on it, downloads them and serves them through an OpenAI compatible API. Once a model is downloaded it works offline.

There is no GPU requirement. NVIDIA (including older cards like the GTX 10 series), AMD, Intel, Apple Silicon and CPU-only machines all work.

Ivme is a single program. Put it anywhere, a USB drive included, and start it. Models and settings are kept in an `ivme-data` folder next to it, so the same drive works on another computer.

## Download

Get the file for your system from the Releases page:

| System | File |
| --- | --- |
| Windows | `Ivme.exe` |
| Linux | `ivme-linux-amd64` (run `chmod +x ivme-linux-amd64` once) |
| macOS, Apple Silicon | `ivme-macos-arm64` |

The programs are not code-signed yet, so the first start shows a warning:

- Windows: SmartScreen says "Windows protected your PC". Click **More info**, then **Run anyway**.
- macOS: the file is blocked because it was downloaded from the internet. Run `xattr -d com.apple.quarantine ivme-macos-arm64 && chmod +x ivme-macos-arm64` once in Terminal, or allow it under System Settings, Privacy & Security.

Each release has a `SHA256SUMS.txt` to check the download against.

The first model download also fetches the llama.cpp engine: Vulkan on Windows and Linux, Metal on macOS. NVIDIA owners can switch to the CUDA build in Settings.

## What it does

- Detects graphics cards, memory and free disk space, and grades every model as fast, good, slow or too large for this computer.
- Picks the quantization that fits and says why.
- Downloads from Hugging Face over several connections at once, with resume and checksum verification. Unfinished downloads come back after a restart.
- Uses models you already have in Ollama, or any GGUF file, without copying them.
- Lets you choose the disk models are saved to (C:, D:, an external drive) in Settings, and move the models you already have there with one click. FAT32 drives, which cannot hold files over 4 GB, are pointed out.
- Spreads a model over the graphics card, RAM and SSD. For mixture-of-experts models the shared layers, the cache and as many experts as fit go to the graphics card; the other experts stay memory-mapped, so the system keeps the busy ones in RAM and reads the rest from the SSD. Models bigger than the memory can still run this way, and every model shows where it will live.
- Discover searches every open GGUF chat model on Hugging Face live: sort by popularity, downloads, likes or date, filter by Turkish, coding, vision or "runs well here", and see an estimate for this computer next to each one.
- Finds models that LM Studio, Hugging Face, llama.cpp, Jan and GPT4All already downloaded, and uses them without copying.
- Connects coding agents: OpenCode and Pi with one click, Claude Code and Codex with a command to copy.
- Speaks English, Turkish, German, Spanish and French; pick one at the bottom of the sidebar.
- Usage page with tokens, writing speed and a one-year activity grid. Only numbers are kept, on this computer.
- Starts the engine with settings that fit the machine and falls back to safer ones if loading fails.
- Frees the graphics card when a model has been idle for a while.
- Chat window with saved conversations, attachments (text and code files; images and PDFs for models that can read them), copy and regenerate, plus a speed test and per-model engine settings.
- Translate page: type, paste or open a text file and translate it between Turkish, English and 18 other languages. A model on this computer does it offline and the text never leaves the machine; long texts are split into parts so small models keep up. The default language and model are in Settings → Translate, and any chat answer can be sent to the translator.
- Compare page: ask two to four models the same question and read the answers side by side, with time and speed. Names can stay hidden until you pick the best answer, and any answer can go on as a chat.
- Ctrl+K searches everything: chats (titles and messages), models, pages and settings.
- Memory: sentences you say about yourself are kept in Ivme's folder and known in new chats. You can see, add and delete them in Settings → Memory; cloud models get them only if you allow it.
- Characters: ready-made helpers such as a code master or an English teacher, and your own.
- PDF files work with models on this computer too. Of a long file the model gets the parts that fit the question. Scanned pages without text cannot be read. The reader is [PDF.js](https://mozilla.github.io/pdf.js/) (Apache-2.0).
- Take Ivme with you: Settings → Storage copies the program, chats, memory, pictures and settings to a USB stick or another disk, and it opens from there on other computers with the same system.
- One-click update, checked against the release's checksums, and a warning when memory runs out.
- Fast answers: the bolt next to the message box turns off the thinking of models that can answer without it, so the answer starts right away.
- Web search in the chat: the globe next to the message box, or simply writing "search the web for…" / "internette ara…". It works with every model, local or cloud: Ivme searches with DuckDuckGo (Wikipedia when that refuses), reads the best pages and gives the text to the model; the sources are listed above the answer and linked as numbers in it. Only the search words leave the computer, and only when a search is on. DuckDuckGo has no official API for this, so it sometimes limits searches.
- Images page: describe a picture, pick a style and a shape. It is drawn on this computer without internet by [stable-diffusion.cpp](https://github.com/leejet/stable-diffusion.cpp) (SD Turbo or Z-Image Turbo, downloaded from the page once), with a live preview, or by a Google Gemini or OpenAI image model with your own key. Gemini can also change a picture you add. Pictures are kept on this computer in `images` inside the data folder.
- Cloud models for when a model is too large for this computer: connect your own key for Claude (Anthropic), Google Gemini, OpenAI, OpenRouter, Groq or Hugging Face, or any OpenAI compatible server, in Settings → Cloud models. Picked models appear in the chat next to the local ones. Keys stay in Ivme's settings file on this computer; messages sent to a cloud model go to that provider.
- OpenAI compatible API at `http://127.0.0.1:11500/v1` and Anthropic compatible API at `http://127.0.0.1:11500`. Editors and coding agents such as Continue, Cline, Open WebUI or Claude Code can use local models this way; a model loads on its first request.

## Command line

```
ivme                 open the app
ivme serve           run the API without a window
ivme pull <model>    download a model, e.g. gemma-4-e4b
ivme list            show installed models
ivme profile         show detected hardware
```

Options: `--data DIR` to choose the data folder, `--port N` to change the port (default 11500).

## Building

Go 1.24 or newer, no other dependencies.

```
go build -o ivme ./cmd/ivme
GOOS=windows go build -ldflags "-H=windowsgui" -o Ivme.exe ./cmd/ivme
go test ./...
```

The tests use a small fake engine (`tools/fakellama`), so they need neither a GPU nor a model.

## License

MIT
