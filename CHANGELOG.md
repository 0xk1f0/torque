# Changelog

Forked and reworked as **client-only** — the encrypted Sendspin client.

## [Unreleased]

### Added

- **Pinned pre-release on manual runs.** Triggering the `Build all Targets`
  workflow now force-updates a single pinned pre-release (`nightly` tag) at
  `HEAD`, uploading every binary, its raw `.sha256` checksum, a combined
  `SHA256SUMS`, and Debian 13 ("trixie") `.deb` packages
  (`scripts/package-deb.sh`, amd64/arm64/armhf).
- **The `.deb` installs a systemd unit** (`torque.service`), the
  `/etc/default/torque` conffile, and a postinst that creates the unprivileged
  `torque` runtime user — install the package and `systemctl enable --now
  torque`.

### Performance

- **Volume/mute path: fast paths for the two steady-state settings.** At volume
  100 (the default) the perceptual curve is the identity, so `Write` used to
  multiply every sample by a 1.0 float multiplier with int64 narrowing and a
  copy; it now returns the in-range input slice untouched. Muted is now a
  memset instead of a per-sample multiply-and-clip. Measured on a 48kHz/16-bit
  stereo 20ms chunk: ~4.2× faster at volume 100 (783 ns vs 3255 ns) and ~33×
  faster muted (99 ns vs 3262 ns); the out-of-range clamping contract is
  preserved for inputs outside the 24-bit range.
- **Time filter reads no longer serialize.** The Kalman filter is read far more
  than written — every scheduled chunk converts server→client time across the
  receiving goroutines, while a write happens only on a ~10s clock-sync burst.
  `TimeFilter` now uses an `RWMutex` (write-side only in `Update`/`Reset`).
  Measured under 16-way parallel load: `ServerToLocalTime` 103 ns → 61 ns,
  `ComputeClientTime`/`ComputeServerTime` ~37 ns → ~25 ns.
- **Ring buffer: no per-sample modulo in the hot loops.** The real-time audio
  callback and `Write` wrapped every position advance in `% size`; both now use
  a wrap-at-end branch instead of a division.

### Fixed

- **No audio after a reconnect.** Receivers rebuilt by the reconnect loop were
  missing the player's stream and command handlers, so `stream/start` never
  opened the output and server volume/mute was ignored. Playback only survived
  because the device was never closed, which is why every idle-CPU fix that
  closed it caused silence.
- **Idle CPU: the output device is released when nothing is playing.** It is
  closed 10 s after a stream ends or the connection drops, and the next
  `stream/start` reopens it.
- **Clock sync stops recovering after long idle (reintroduced, with a
  conservative threshold).** If the server or an intermediary (NAT/load
  balancer) silently dropped the idle connection, the connection went
  half-open: sync probes' writes "succeeded" into the void and the blocking
  read loop saw no error, so the client logged "sync sample timed out" on every
  10 s burst forever and never reconnected. The periodic clock-sync loop now
  counts consecutive bursts that get zero replies and, only after several in a
  row (~30 s of silence), forces the connection closed to trigger teardown and
  the Player's reconnect loop. A single silent burst or a burst skipped due to
  sync-lock contention is never treated as a dead connection, so a healthy or
  temporarily slow server is never reconnected needlessly (an earlier,
  too-aggressive version could kill a live connection — a potential cause of
  dropped audio — and was corrected).
- **Malgo output: no more 1 ms busy-poll in `Write` when the ring is full.** A
  stalled callback turned the full-ring wait into a ~kHz spin. `Write` now
  blocks on a channel the audio callback signals after each drain, keeping the
  50 ms stall timeout so a genuinely dead callback still errors out. Covered by
  a `-race` test that drives the write/drain handshake to rule out deadlock or
  lost wakeups.
- **Playback cutouts ("few seconds of audio, then ~10–15s silence, then
  resumption") from scheduler late-drop storms.** The scheduler dropped any
  buffer more than 50ms past its play time, but once the pipeline slipped that
  far behind — a shifted clock mapping, a decode stall, or a network hiccup —
  every subsequently arriving chunk was also late, so the client dropped the
  whole stream one-by-one and stayed silent until the ~10s clock-sync burst or a
  stream restart rescued it. `processQueue` now detects a desync storm (head of
  queue >250ms late), flushes the backlog, and re-enters buffering, bounding the
  outage to roughly `--buffer-ms` instead of a burst interval.
- Enriched the `Dropped late buffer` log with the chunk's server-side lead,
  clock-sync RTT/quality/age (`server_lead=…, rtt=…, quality=…, sync_age=…`) so
  a future occurrence shows whether the timestamp mapping or the pipeline is at
  fault, and added a periodic 5s `Scheduler stats` line for the timeline.
- **Decode moved off the network read loop.** `handleAudioChunk` used to decode
  inline on the single `readLoop` goroutine; on constrained devices CPU-bound
  codec work stalled network reads and starved `client/time` replies — a route
  into the late-drop storms above. Raw chunks now go through a bounded
  (128-entry ≈2.5s) FIFO to a dedicated decode worker, and each chunk carries a
  stream generation so async-decoded audio from a superseded track is dropped
  instead of bleeding into the new stream.
- **`stream/clear` drops in-flight decode work.** A seek/track-jump cleared the
  scheduler buffer but left raw chunks already queued for async decode valid,
  so they could be decoded after the clear and replay pre-jump audio. The clear
  now retires the decode generation, discarding that in-flight audio.
- **Malgo output: no allocations on the real-time audio callback.** The
  callback recreated its `[]int32` scratch every ~20ms period; on constrained
  devices the resulting GC stop-the-world pauses stall the callback and cause
  underruns. The scratch is now grown once and reused.
- **Malgo output: reuse the volume scratch under the output mutex.** `Write`
  no longer allocates a fresh slice per chunk, and `SetVolume`/`SetMuted`
  serialize with `Write` — eliminating a data race on `m.volume`/`m.muted`
  (reads in `Write`/`applyVolume` vs. writes from the control path).
- **Malgo output: drain the ring when a same-format stream reuses the device**,
  so residual samples from the previous track don't play at the head of the
  next one.
- **Reconnect: guard against a nil recovered receiver** before calling Connect
  in `reconnectWithBackoff`, so a future constructor error can never panic on a
  nil dereference.

## [0.1.0] - 2026-11-10

### Changed

- Forked `Sendspin/sendspin-go` and stripped every server component: the v2
  server (`pkg/protocol/server`), the legacy engine and TUI (`internal/server`,
  `internal/ui`), mDNS discovery, the legacy player/server SDK code, and the
  server CLI.
- The product is the spec-conformant encrypted client: `ReceiverV2`/`PlayerV2`
  (`pkg/sendspin`), the Noise transport (`pkg/protocol/secure`), the client
  session and pairing (`pkg/protocol/session`), player-audio chunk parsing
  (`pkg/protocol/playback`), codec decode + malgo output (`pkg/audio`), and the
  Kalman clock filter (`pkg/sync`).
- Single CLI: `cmd/torque`; multi-architecture builds via
  `.github/workflows/v2-client.yml` and `Dockerfile`
  (amd64/arm64/armv7/armv6, including the Pi Zero W).
- Build on Go 1.27; module dependency set reduced (no TUI, discovery, mp3, or
  YAML dependencies).
