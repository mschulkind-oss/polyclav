# Changelog

All notable changes to polyclav are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Audio memory locking:** On Linux, polyclav now locks its audio working set in RAM with `mlockall` after startup patch loading so swapped-out pages do not cause dropouts on the real-time audio thread. After 30 minutes without MIDI activity, pinned memory unlocks so idle RAM can be reclaimed, then re-locks on the next MIDI event before the note reaches the audio thread. Configure this in `[audio]` with `lock_memory` and `memory_lock_idle_minutes`. If `RLIMIT_MEMLOCK` prevents locking, polyclav logs a startup warning and continues without memory locking.

## [0.3.2] - 2026-10-27

Windows builds now include `polyclav-components` and automatic `sfizz` installation so `.sfz` patches work out of the box.

### Added

- **Windows `sfizz` bootstrap:** Running `polyclav bootstrap` on Windows now installs `sfizz` so `.sfz` soundfont patches play without manual DLL setup.
- **Windows `polyclav-components` binary:** Release builds for Windows now ship a statically linked `polyclav-components` helper alongside `polyclav`.

## 0.3.x

Earlier releases built the Linux PipeWire host with SF2/SF3 (`oxisynth`), SFZ (`sfizz`), LV2, CLAP, and native synth backends, the Novation Launchkey integration, the embedded web settings UI, and macOS/Windows `cpal` output backends with static Windows binaries.
