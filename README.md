# Catbox Batch Manager v3.4.3

Windows x64 batch image uploader and category manager, based on OOJL/shangchuantupian v3.3.0. Go 1.23+, standard library only. No additional runtime required for the EXE.

## Changes

- Added a user-selectable network mode: Windows manual system proxy, Go environment proxy/direct connection, or an explicitly specified trusted HTTP/HTTPS/SOCKS5 proxy. Windows PAC/WPAD and browser-specific proxy extensions are not interpreted. The selected mode is shown in the UI. Optional HTTP/1.1 mode disables connection reuse; default enabled. No automatic alternate-route retries.
- Multipart uploads use the original filename and MIME type inferred from its extension. Failure diagnostics include HTTP protocol, declared request and response lengths, whether Go completed writing the request, and whether a connection was reused. This tests request compatibility; it does not prove Catbox received or stored an ambiguous upload.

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
3. Start with one worker and a 1-2 second interval if the service has been unstable. The default cooldown is 5 seconds; use a longer base if transient errors persist. Already successful uploads are skipped. Changing the base does not cancel any cooldown already in effect.
4. When an upload is uncertain, review the Catbox account. If the file was not received, select the record(s), check the retry confirmation, and upload again. Do not resubmit files that already reached Catbox.

Catbox file links are public. The userhash is held in memory, not written to task JSON or export files. The local UI listens only on localhost and requires the per-session token. Follow Catbox usage rules and server retry instructions.

## Build

```sh
go test ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags='-s -w -H=windowsgui' -o CatboxBatchManager.exe .
```

On Windows, `build-windows.bat` performs the tests and builds the executable. The supplied EXE is unsigned. The source was reconstructed from the v3.3.0 repository files because direct GitHub clone/download was unavailable in the build environment. Tested against local mock HTTP endpoints; no real Catbox uploads or native Windows GUI execution were performed.
