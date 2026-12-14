# polish

Continuous testing of Android browser builds on real phones.

polish watches a drop folder for new browser builds (Chrome, Chrome WebView, Opera, …). For each new build it does the following on every connected phone:

1. Installs the build.
2. Opens your test page.
3. Collects the page's results through a callback.
4. Watches logcat for renderer and browser crashes, including out-of-memory.

The test is repeated many times per phone so you get statistically meaningful pass, flake and crash rates. Results go into SQLite and are shown in a web UI.

```
drop folder ─► watcher ─► scheduler ─► one worker per phone
                                        install → adb reverse → logcat crash watch → open URL → wait
test page ── POST /cb/<run> ──► polish (SQLite) ──► UI on :8090
```

## Quick start

```powershell
adb start-server                      # polish talks to the adb server; it does not start it
copy polish.example.yaml polish.yaml  # then edit watch_root, test_url, browsers
go build -o polish.exe ./cmd/polish
.\polish.exe serve -config polish.yaml
```

Open http://localhost:8090.

If `watch_root` already contains builds you don't want tested, add `-ignore-existing` to the first start (see [Drop folder](#drop-folder)).

polish taps through the first-run screens of browsers it has rules for (see [First-run screens](#first-run-screens)). For any other browser, open it once by hand on every phone and get past its welcome, sign-in and notification screens. Either way, check for the **local network access** prompt (see below). Installs use `pm install -r`, which keeps app data, so this only has to happen once per phone.

## Drop folder

```
<watch_root>/<package_name>/<version_name>/<version_code>/*.apk
e.g. D:/apk-drops/com.opera.browser/100.0.0.1/1000001/{base.apk, split_config.arm64_v8a.apk, ...}
```

A version folder is installed only when **all** of these are true:

- its file names, sizes and modification times have not changed for `stable_polls` consecutive scans;
- it contains no partial or temporary files (`*.part`, `*.tmp`, `*.crdownload`, `~*`, dotfiles);
- every `.apk` opens as a complete zip and contains `AndroidManifest.xml`.

If your pull tool can write a `.done` file into the folder after it finishes, polish skips the stability wait.

Each build is tested once: polish records it in the database and skips it after a restart. Re-test it from the UI or with `polish retest`.

**Pointing polish at a folder that already has builds.** By default every build in the folder counts as new and is tested on every phone. To skip the backlog, start polish once with `-ignore-existing`:

```powershell
.\polish.exe serve -config polish.yaml -ignore-existing
```

Version folders that exist when polish starts are recorded but not tested. That includes folders still being copied, which are recorded once complete. They appear in the UI and can be re-tested. Builds that arrive later are tested as usual. Since the skipped builds are now in the database, you can drop the flag on later starts. If you keep it, builds that arrived while polish was stopped are skipped too.

polish reads the package, versionName, versionCode and **minSdkVersion** from the base APK's manifest. If they disagree with the folder names, it logs a warning and uses the manifest values.

## What happens per device

1. **Unsupported OS.** If the build's `minSdkVersion` is higher than the phone's API level, the run is recorded as `unsupported_os`. The detail looks like `requires API 30 (Android 11+); device is API 29 (Android 10)`, and nothing is installed. `INSTALL_FAILED_OLDER_SDK` from the installer is reported the same way.
2. **Install.** This is the equivalent of `adb install-multiple -r -t -d *.apk`. Because go-adb has no `pm` support, polish:
   1. pushes the APKs to `/data/local/tmp/polish`;
   2. runs `pm install-create`, then `pm install-write` for each split, then `pm install-commit`.

   For a `webview_provider`, polish then runs `cmd webviewupdate set-webview-implementation <pkg>`.
3. **Prepare.** Before anything else touches the screen, polish stops it from sleeping (`settings put global stay_on_while_plugged_in 15` and `settings put system screen_off_timeout 2147483647`), turns it on (`input keyevent KEYCODE_WAKEUP`) and unlocks it (`wm dismiss-keyguard`). The phone's own sleep settings are put back when the run ends, whatever the outcome. If polish is killed mid-run, the next run still restores the values it first saw on that phone. `wm dismiss-keyguard` can't get past a PIN, pattern or password, so set each test phone's screen lock to **None** or **Swipe**. polish then runs `adb reverse tcp:8090 tcp:8090` and force-stops the browser.
4. **Crash watch.** polish streams `logcat -b crash,events,main -v threadtime -v epoch -T <now>` (see [Crash detection](#crash-detection)).
5. **Launch.** polish runs `am start -a VIEW -d '<test_url>&cb=http://127.0.0.1:8090/cb/<run>' -p <pkg>`. For WebView providers, the `webview_host` app is launched instead.
6. **First-run screens.** Until the page sends its first message, polish dumps the screen with uiautomator and taps through known setup screens (see [First-run screens](#first-run-screens)).
7. **Wait.** The run ends with one of these statuses:

| status | meaning |
|---|---|
| `passed` / `failed` | the page sent its final `result` |
| `crashed` | a renderer or browser crash (native, Java, OOM or LMK kill) was seen, and no result arrived within `crash_grace` |
| `hung` | no message from the page for `heartbeat_timeout` |
| `timeout` | no final result within `run_timeout` |
| `unsupported_os` | the build's minSdk is above the phone's API level |
| `install_failed`, `error` | an infrastructure problem; see the detail text |
| `cancelled` | cancelled by a user, or skipped because an earlier iteration was `unsupported_os` or `install_failed` |

## Repeated runs and statistics

Each new build is tested `repetitions` times on every phone. Set this globally or per browser; the example config uses 1000. One build creates one **batch**.

- **Install once.** Iterations 2 to N reuse the installed build. polish checks the installed `versionCode` first, and only force-stops and relaunches the browser.
- **Fair queues.** Each phone's queue serves batches round-robin. A 1000-run batch therefore doesn't block a new build or a retest; they interleave.
- **No wasted runs.** If iteration 1 is `unsupported_os` or `install_failed`, the remaining iterations on that phone are cancelled.

How many repetitions you need: with **0 failures in N runs**, the failure rate is below about **3/N** at 95% confidence.

| repetitions | proven failure rate (95%) |
|---|---|
| 100 | < 3% |
| 1000 | < 0.3% |
| 3000 | < 0.1% |

Detecting a *change* between versions needs more runs. For example, telling 1% from 2% flakiness reliably takes about 2,000–3,000 runs per version. Budget the time as roughly `repetitions × (suite duration + ~10 s relaunch)` per phone. The phones run in parallel, and the batch page shows an ETA.

The UI reports:

- **Pass rate with a 95% Wilson confidence interval** for each version on each phone (matrix cells), each batch, and each version overall.
- **Flaky tests:** each test's failure rate across the batch, with a confidence interval and an example error.
- **Crash rate** and crash kinds.
- **Regressions:** each version is compared with the previous one using a two-proportion test. "Worse than X" means p < 0.01.

You can cancel a running batch from its page, or with `POST /api/batches/<id>/cancel[?device=SERIAL]`.

## Crash detection

polish attributes processes **by name**. A watched package `P` matches `P` itself and every child process `P:…`. That covers the Chromium renderer (`P:sandboxed_process0:…`), privileged and GPU processes, and the WebView provider and host app for WebView runs. Names are used because renderer PIDs change.

| source | detects |
|---|---|
| crash buffer: tombstone `>>> P:sandboxed_process0… <<<`, `Fatal signal N (SIGx)` | `native_crash` |
| … with OOM markers in the abort message (`Out of memory`, `FatalProcessOutOfMemory`, `OOM`, …) | `renderer_oom` / `browser_oom` |
| `AndroidRuntime … Process: P` | `java_crash` |
| `lowmemorykiller`/`lmkd` `Kill 'P:…'`, `am_kill … [lmk/low mem]` | `lmk_kill` (an OS-level OOM, which writes no tombstone) |
| `am_proc_died`, `ActivityManager … has died` | `process_died` (never fails a run; dropped entirely from passing runs, since Chromium routinely recycles spare renderers) |

Each crash is stored with roughly 230 lines of logcat around it and shown on the run page. If the page still delivers its result within `crash_grace` (for example when an unrelated spare renderer was killed), the run keeps its pass/fail status and the crash is recorded alongside it.

### Validating crash detection

`web/crash-test-page.html` misbehaves on purpose. Serve the `web/` folder (for example `python -m http.server 8000` inside it), set `repetitions: 1`, and point `test_url` at the page with a `mode`, e.g. `http://<pc-ip>:8000/crash-test-page.html?mode=oom-js`. Drop a build (or use **Re-test**) and compare the run's status with the table. Opening the page without `mode` lists the modes as links, for trying them by hand.

| mode | what it does | expected run |
|---|---|---|
| `pass` | control | `passed` |
| `fail` | failing test + uncaught error | `failed`, no crash recorded |
| `oom-js` | fills the V8 heap with small objects | `crashed`, `renderer_oom` |
| `oom-buffer` | allocates and touches ArrayBuffers | `crashed`, `lmk_kill` or `renderer_oom` |
| `oom-dom` | creates DOM nodes until Blink's heap runs out | `crashed`, `renderer_oom` |
| `hang` | busy-loops the main thread | `hung` after `heartbeat_timeout` |
| `silent` | stays alive but stops heartbeats | `hung` after `heartbeat_timeout` |
| `manual` | keeps heartbeating; you type `chrome://crash` in the address bar | `crashed`, `native_crash` |

Each mode first reports `warmup` passing tests (default 5), and the crashed run should still show them: that checks partial results survive. `chunk_mb` (default 64) sets the allocation step. A mode that fails to trigger reports a `fail` result saying "expected a crash but the page survived", so it never passes silently.

What to look for if a run doesn't match:
- `native_crash (SIGTRAP)` instead of `renderer_oom`: the tombstone was found but no OOM marker was in it. Release Chrome builds are stripped, so the OOM may not be named in the backtrace. The crash excerpt on the run page shows what was logged; the OOM patterns live in `internal/crash/crash.go`.
- `hung` for an OOM mode: Chrome's own OOM intervention may have paused the page ("This page uses too much memory") instead of letting the renderer die, or the renderer died without anything polish recognised. Check the excerpt and `adb logcat -b crash` by hand.
- `lmk_kill` is a correct outcome for OOM modes on phones with little RAM: the OS killed the renderer before V8 hit its heap limit.
- Raise `heartbeat_timeout` if a slow phone hits `hung` while still allocating.

## First-run screens

A freshly installed or reset browser shows setup screens before it opens any URL. After launching, polish repeatedly runs `uiautomator dump /dev/stdout | cat` (streamed over adb, so nothing is written to the phone) and applies the first rule that matches the screen. It stops when:
- the page sends its first message;
- the screens are done (nothing has matched for 3 dumps in a row after at least one tap);
- `first_run.max_duration` passes.

If the same rule matches 3 times in a row (its tap has no effect), polish gives up. Every tap is added to the run's log, with source `polish first-run`.

Built-in rules live in [internal/firstrun/rules.yaml](internal/firstrun/rules.yaml):
- **Opera:** verified on Opera 104.4 / Android 16 with the English UI. polish taps **Next** on the welcome screen, which accepts Opera's terms. It skips "set as default browser" and notifications. On the data-collection screen it chooses **Customize → Deselect all → Confirm** (it never taps **Allow**), then taps **Start browsing**. Opera then opens the URL from the launch intent.
- **Chrome:** taken from Chrome's resource names and not yet verified on a device.
- **Every browser:** Android's runtime permission dialog (for example notifications) is declined.

Rules match on node text, so non-English phones need their own rules.

**Adding a browser.** Reset it on a phone (`adb shell pm clear <pkg>`), then for each screen:

```powershell
.\polish.exe firstrun -package com.example.browser -dry-run
```

This prints the screen's nodes (resource-id, text, content-desc, bounds) and which rule would fire. Write rules into a file and point `first_run.rules_file` at it:

```yaml
com.example.browser:                 # package under test, or "*" for every run
  - name: example-skip-intro         # unique; reusing a built-in name replaces that rule
    note: Intro carousel
    match:                           # every field given must match
      id: com.example.browser:id/skip    # also: text, text_regex, desc, desc_regex, class, checked, package
    action: tap                      # tap (default) | back | key KEYCODE_...
```

Rules are tried in order: your file first, then the built-in rules, then the `"*"` rules. Put rules for detail screens before the rules for the screens that lead to them. A rule only matches nodes of its own package unless it sets `package`, so it can't tap another app. Then check the whole flow, as a test run would do it:

```powershell
.\polish.exe firstrun -package com.example.browser -launch https://example.com/ -rules my-rules.yaml
```

Set `first_run: false` on a browser to turn this off for it, or `first_run.enabled: false` to turn it off everywhere.

## Callback contract (v1)

Include `web/polish-client.js` in the test page before anything else. It does the following:

- reads `cb`, sets `window.callbackurl`, and reports environment, progress, console output, errors and results;
- captures `console.*`, uncaught errors, unhandled rejections, failed resource loads, CSP violations, deprecation/intervention reports and long tasks;
- sends with `fetch(…, {keepalive})` and `Content-Type: text/plain`, so requests need no CORS preflight, and falls back to `sendBeacon` when the page is hidden;
- batches tests and logs.

Without `cb` it does nothing, so the page still works when opened by hand. See `web/example-test-page.html`.

```js
await polish.run("storage", "IndexedDB opens", async () => { ... });   // times + reports one test
polish.test({suite, name, status: "pass"|"fail"|"skip"|"error", durationMs, error, logs});
polish.progress(done, total, current);
await polish.result();          // computes the summary; ends the run
```

Every POST to `/cb/<runID>` has this shape:

```json
{ "v": 1, "type": "start|heartbeat|test|log|result", "seq": 12, "ts": 1765400000000, ... }
```

| type | fields |
|---|---|
| `start` | `env`: `userAgent`, `userAgentData` (incl. high-entropy `fullVersionList`, `platformVersion`, `model`), url, languages, viewport, screen, DPR, cores, `deviceMemory`, connection, color scheme, WebGL vendor/renderer, feature detection, `memory`, navigation timing |
| `heartbeat` | `progress: {done,total,current}`, `memory` (every 15 s, tells a hung page from a slow one) |
| `test` | one test `{suite,name,status,durationMs,error:{message,stack,expected,actual},logs}` or a batch `tests:[…]` |
| `log` | `entries: [{level, ts, message, source, line, col, stack}]` |
| `result` | `status`, `summary: {total,passed,failed,skipped,durationMs}`, `memory`, `performance: {longTasks, measures, pageLoad}`; may also carry `tests`, `logs`, `errors` |

The server is lenient. Any JSON is stored raw. A body with no `type` but with `status` counts as the final result, and log entries can be plain strings. Tests are streamed as they finish, so partial results survive a renderer crash.

**Chrome version mapping.** For each browser build, polish records the Chromium version in `chrome_map` (and the `v_chrome_map` view), e.g. `Opera 100.0.0.1 → Chrome 150.0.6000.12`. The preferred source is the `Chromium` brand in `userAgentData.fullVersionList`, because reduced User-Agent strings zero the minor version. The fallback is `Chrome/x.y.z.w` from the UA string.

## Retesting

Use any of these to retest:

- **UI:** a browser's page → *Re-test*. Pick the version, devices, repetitions and reason, and optionally force a reinstall. Each run page also has a one-click re-test on that device.
- **CLI:**
  ```powershell
  .\polish.exe retest -package com.opera.browser -reason "fix #123" -repeat 200
  .\polish.exe retest -package com.android.chrome -version-code 677812345 -device R58M12345AB -reinstall
  .\polish.exe runs -package com.opera.browser -status crashed
  ```
- **API:** `POST /api/retest` with `{"package", "version_code"?, "devices"?, "reinstall"?, "reason"?, "repeat"?}`. It returns `202 {batch_id, run_ids, skipped}`. It returns `409` if every requested device already has that version queued in another batch.

A retest skips the install when the phone already has that versionCode installed.

Other endpoints:

- `GET /api/runs?package=&status=&device=&batch=&limit=`
- `GET /api/runs/<id>`
- `GET /api/batches/<id>`
- `GET /api/chrome-map`
- `GET /api/devices`

## Things to know

- **adb server.** polish uses `github.com/pgaskin/go-adb` and connects to the adb server on `adb_server_addr`. Keep the server running, for example as a startup task.
- **Local Network Access (Chrome 142+)** may show a one-time permission prompt the first time a public website calls `http://127.0.0.1`. Allow it once per browser per phone, or serve the test page from a local/private address.
- **Trichrome.** Chrome on Android 10+ depends on the TrichromeLibrary package of the same version. If it isn't installed, Chrome's install fails with `INSTALL_FAILED_MISSING_SHARED_LIBRARY`. Have the pull tool drop the library as its own package folder.
- **Database size.** Every iteration stores its test results. Raw payloads of passing repeat iterations are pruned unless `keep_passing_events: true`. As a rough guide, 1000 iterations × 7 phones × 500 tests is about 3.5M rows per build.
- Some OEM builds don't let `shell` read the crash buffer. polish logs a warning, and crashes then appear as `hung` or `timeout`.
- On restart, runs that were in progress are marked `error`, and queued runs are resumed.
