# Catbox Batch Manager v3.5.0

Windows x64 batch image uploader and category manager, based on OOJL/shangchuantupian v3.3.0. Go 1.23+, standard library only. The new default uploader calls the curl.exe installed in the Windows system directory (Windows 10/11); the old Go engine is available for manual comparison. No separately installed language runtime is needed.

## Changes

- New default cURL upload engine: each request invokes the system cURL executable directly using the documented Catbox multipart API. No shell commands, automatic engine/route switching, or disabled TLS verification. The Userhash is passed through stdin as a literal form field, never in command-line arguments or persisted files.
- The first image in each cURL run is a single-request probe. Only a successful response opens the configured concurrency. HTTP 200 with no valid URL, interrupted transfer, or other ambiguous response pauses the queue immediately; only in-flight requests finish. No automatic resend of ambiguous files. Definite 429 responses still use the existing bounded retry policy and shared Retry-After deadlines.
- cURL failure diagnostics show exit code, HTTP status and protocol, bytes sent/received and elapsed time. An HTTP status alone does not establish that the file was stored. Raw response headers and child stderr are not persisted.
- Network modes: environment proxy/system routing (including TUN), Windows manual system proxy, explicit trusted HTTP/HTTPS/SOCKS5 proxy, or no application-level proxy. PAC/WPAD and browser-specific proxy extensions are not resolved. HTTP/1.1 compatibility is optional and off by default; cURL uses a separate process per request.
- Go remains a manually selected comparison engine with its v3.4.3 behavior and bounded cooldowns. No silent fallback.

- Shared request-start interval, 0-10 seconds (default 1 second), for all workers.
- Empty or invalid successful HTTP responses, network interruptions and 5xx responses become `uncertain`. They are NOT automatically resent. Review the Catbox account before explicitly enabling retry of these records for the next run.
- One queue scheduler owns all recovery decisions. The local cooldown is fixed at 5-30 seconds (default 5), at most three automatic recovery waves per manually started run. A fourth wave pauses without adding another local wait. Successful uploads do not reset that budget. In-flight failures join the same wave, all in-flight requests drain before a single recovery probe, and normal concurrency resumes only after a successful probe. An explicit Retry-After deadline is recorded once per response and the longest applicable deadline is honored; delays are never added together.
- HTTP 429 honors Retry-After (seconds or HTTP date), with at most three attempts. A requested wait over 120 seconds or exhausted 429 attempts pauses the queue. Authentication/authorization failures stop dispatch. Retry-After on transient server errors also extends the shared cooldown.
- Manual pause stops further dispatch and interrupts waits, preserving already-sent requests and the state of unsent items. Cooldowns are retained while the current program instance is running.
- Diagnostic messages include HTTP status, response length and elapsed time where available; account credentials are redacted.
- Existing successful uploads and old task files are preserved. Legacy empty response failures and interrupted requests are conservatively marked uncertain when rescanned.
- Preserves the existing native Windows folder picker/drop window, account-bound task history, category editing, and five output formats (including deduplicated category names). The output directory remains `_catbox_exports`.

## Use

1. Close the previous program, then launch the new EXE as a normal Windows user.
2. Enter the same Catbox Userhash. Select or drag in the same directory, and scan/recover. Existing records in `%APPDATA%\CatboxBatchManager\projects` are reused when file sizes and modification times match.
3. Select the default system cURL engine. For sing-box TUN, start with environment proxy/system routing and one worker, a one-second interval, and HTTP/1.1 compatibility unchecked. If you use a local HTTP/SOCKS5 inbound, explicitly select the configured trusted proxy instead. Test one new pending picture first. Already successful uploads are skipped.
4. When an upload is uncertain, review the Catbox account. If the file was not received, select the record(s), check the retry confirmation, and upload again. Do not resubmit files that already reached Catbox.

Catbox file links are public. The userhash is held in memory, not written to task JSON or export files. The local UI listens only on localhost and requires the per-session token. Follow Catbox usage rules and server retry instructions.

## Build

```sh
go test ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags='-s -w -H=windowsgui' -o CatboxBatchManager.exe .
```

On Windows, `build-windows.bat` performs the tests and builds the executable. The supplied EXE is unsigned. The source was reconstructed from the v3.3.0 repository files because direct GitHub clone/download was unavailable in the build environment. The cURL engine is tested with actual Linux cURL subprocesses against local mock HTTP endpoints, including multipart upload, proxy routing, bounded queue admission, Retry-After, and empty responses. Windows x64 is cross-compiled; native Windows cURL and live Catbox behavior have not been verified.
