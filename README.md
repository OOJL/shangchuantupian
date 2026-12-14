# Catbox Batch Manager v3.4.0

Windows x64 batch image uploader and category manager, based on OOJL/shangchuantupian v3.3.0. Go 1.23+, standard library only. No additional runtime required for the EXE.

## Changes

- Shared request-start interval, 0-10 seconds (default 1 second), for all workers.
- Empty or invalid successful HTTP responses, network interruptions and 5xx responses become `uncertain`. They are NOT automatically resent. Review the Catbox account before explicitly enabling retry of these records for the next run.
- Shared cooldown of 30, 60, then 120 seconds for consecutive transient errors. A fourth consecutive transient error stops dispatch. A successful later request resets the consecutive error counter, but never shortens a previously imposed cooldown.
- HTTP 429 honors Retry-After (seconds or HTTP date), with at most three attempts. A requested wait over 120 seconds or exhausted 429 attempts pauses the queue. Authentication/authorization failures stop dispatch. Retry-After on transient server errors also extends the shared cooldown.
- Manual pause stops further dispatch and interrupts waits, preserving already-sent requests and the state of unsent items. Cooldowns are retained while the current program instance is running.
- Diagnostic messages include HTTP status, response length and elapsed time where available; account credentials are redacted.
- Existing successful uploads and old task files are preserved. Legacy empty response failures and interrupted requests are conservatively marked uncertain when rescanned.
- Preserves the existing native Windows folder picker/drop window, account-bound task history, category editing, and five output formats (including deduplicated category names). The output directory remains `_catbox_exports`.

## Use

1. Close the previous program, then launch the new EXE as a normal Windows user.
2. Enter the same Catbox Userhash. Select or drag in the same directory, and scan/recover. Existing records in `%APPDATA%\CatboxBatchManager\projects` are reused when file sizes and modification times match.
3. Start with one worker and a 2-3 second interval if the service has been unstable. Already successful uploads are skipped.
4. When an upload is uncertain, review the Catbox account. If the file was not received, select the record(s), check the retry confirmation, and upload again. Do not resubmit files that already reached Catbox.

Catbox file links are public. The userhash is held in memory, not written to task JSON or export files. The local UI listens only on localhost and requires the per-session token. Follow Catbox usage rules and server retry instructions.

## Build

```sh
go test ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags='-s -w -H=windowsgui' -o CatboxBatchManager.exe .
```

On Windows, `build-windows.bat` performs the tests and builds the executable. The supplied EXE is unsigned. The source was reconstructed from the v3.3.0 repository files because direct GitHub clone/download was unavailable in the build environment. Tested against local mock HTTP endpoints; no real Catbox uploads or native Windows GUI execution were performed.
