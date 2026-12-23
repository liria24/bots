# Third-Party Notices

This repository and its container image bundle or integrate the following third-party software, dictionaries, and acoustic voice models.

---

## Open JTalk / hts_engine API

- Packages: `open-jtalk`, `libhtsengine1` (Debian trixie)
- Resident worker static library: `r9y9/open_jtalk` (`1.11`, commit `462fc38e7520aa89e4d32b2611749208528c901e`, tarball SHA-256: `c2d9c5e83d8ae7c9f8564f73224523a70bab3e10aa808f60609a6ed59d3f9db3`) linked statically into `/usr/local/bin/ojt-worker` alongside dynamically linked `libhtsengine1`
- License: Modified BSD License (3-Clause)
- Copyright:
  - Copyright (c) 2008-2018 Nagoya Institute of Technology, Department of Computer Science
  - Copyright (c) 2001-2018 Tokyo Institute of Technology, Interdisciplinary Graduate School of Science and Engineering
- Full Debian license text in container image: `/usr/share/licenses/bots/open-jtalk-copyright`

## MeCab NAIST Japanese Dictionary (open-jtalk-mecab-naist-jdic)

- Package: `open-jtalk-mecab-naist-jdic` (Debian trixie)
- License: Modified BSD License
- Copyright:
  - Copyright (c) 2009 Nara Institute of Science and Technology (NAIST)
  - All rights reserved.
- Full Debian license text in container image: `/usr/share/licenses/bots/open-jtalk-mecab-naist-jdic-copyright`

## HTS Voice "nitech_jp_atr503_m001"

- Package: `hts-voice-nitech-jp-atr503-m001` (Debian trixie)
- License: Modified BSD License (3-Clause)
- Copyright:
  - Copyright (c) 2003-2012 Nagoya Institute of Technology, Department of Computer Science
- Path in container image: `/usr/share/hts-voice/nitech-jp-atr503-m001/nitech_jp_atr503_m001.htsvoice`
- Full Debian license text in container image: `/usr/share/licenses/bots/hts-voice-nitech-jp-atr503-m001-copyright`

---

## MMDAgent Example 1.8 — HTS Voice "Mei" (5 emotions)

- Files: `mei_normal.htsvoice`, `mei_happy.htsvoice`, `mei_angry.htsvoice`, `mei_sad.htsvoice`, `mei_bashful.htsvoice`
- Source: `MMDAgent_Example-1.8.zip` (SHA-256: `f702f2109a07dca103c7b9a5123a25c6dda038f0d7fcc899ff0281d07e873a63`)
- Released by: MMDAgent Project Team (http://www.mmdagent.jp/)
- Copyright (c) 2009-2018 Nagoya Institute of Technology, Department of Computer Science
- License: **Creative Commons Attribution 3.0 Unported (CC BY 3.0)** (https://creativecommons.org/licenses/by/3.0/)
- Original notices in container image:
  - `/usr/share/licenses/bots/mei/COPYRIGHT.txt`
  - `/usr/share/licenses/bots/mei/README.txt`

## MMDAgent Example 1.8 — HTS Voice "Takumi" (4 emotions)

- Files: `takumi_normal.htsvoice`, `takumi_happy.htsvoice`, `takumi_angry.htsvoice`, `takumi_sad.htsvoice`
- Source: `MMDAgent_Example-1.8.zip` (SHA-256: `f702f2109a07dca103c7b9a5123a25c6dda038f0d7fcc899ff0281d07e873a63`)
- Released by: MMDAgent Project Team (http://www.mmdagent.jp/)
- Copyright (c) 2017-2018 Nagoya Institute of Technology, Department of Computer Science
- License: **Creative Commons Attribution 3.0 Unported (CC BY 3.0)** (https://creativecommons.org/licenses/by/3.0/)
- Original notices in container image:
  - `/usr/share/licenses/bots/takumi/COPYRIGHT.txt`
  - `/usr/share/licenses/bots/takumi/README.txt`

---

## libopus

- Package: `libopus0` / `libopus-dev` (Debian trixie)
- License: BSD 3-Clause License

## Discord libdave

- Library: `discord/libdave` (`v1.3.0`)
- License: MIT License (with BoringSSL / OpenSSL third-party terms as published upstream)

## VOICEVOX (`ghcr.io/liry24/voicevox-go:0.6.0-minimal`)

- Bundled via multi-stage OCI copy inside the `bots` container image and spawned only on demand as an unprivileged child process (`UID 10001`) over a UNIX domain socket.
- Bundled artifacts:
  - `/usr/local/bin/voicevox-go`
  - `/usr/local/lib/libvoicevox_core.so` (`liry24/voicevox_core` `v0.17.1-liry.3`, fork of `0.17.1`)
  - `/usr/local/lib/libvoicevox_onnxruntime.so*` (`voicevox_onnxruntime` `1.23.2`)
  - `/var/lib/voicevox/models/0.vvm` (`voicevox_vvm` `0.17.1`)
  - Runtime packages: `libjemalloc2` (loaded via `LD_PRELOAD` exclusively for the `voicevox-go` child process), `libgomp1`
- Upstream licenses and terms copied into container image: `/usr/share/licenses/bots/voicevox-go/` (including `TERMS.txt`, `ONNXRUNTIME_TERMS.txt`, `VOICEVOX_CORE_LICENSE`, `OPEN_JTALK_COPYING`, `LICENSE`, `THIRD_PARTY_NOTICES.md`).
- Shares the system Open JTalk dictionary `/var/lib/mecab/dic/open-jtalk/naist-jdic` with `open-jtalk`.
- Audio generated via VOICEVOX must follow the respective VOICEVOX character terms of use and include appropriate attribution (e.g., `VOICEVOX:ずんだもん`).

---

## Chibi-TTS / Chibi-Yomi (`simulacra-inc/chibi-runtime` `v0.2.0`)

- License: **Apache License 2.0 (Apache-2.0)**
- Upstream repositories and pinned revisions:
  - Runtime: `simulacra-inc/chibi-runtime` (`v0.2.0`, commit `2f92f5b1e471a8f871525d7263858e7fcabace5b`, tarball SHA-256: `447c8a5f1daa5958c73895bd03e1a0fb967efac45539ed5e0e5bf13246d8dd2c`)
  - Acoustic model: `simulacra-inc/chibi-tts` (commit `f1d97065f3bd87586e2af41aef24e9acc8569c95`)
    - `/var/lib/chibi/chibi-tts-int8.gguf` (`5,050,656` bytes, SHA-256: `38b778d93e4defa6567f4ecf976be129b7e39ae456b16996d4a2fe670a248b66`)
  - Reading / accent model: `simulacra-inc/chibi-yomi` (commit `d76d99c3c193db5bdd3086cb1723e80fb70749fd`)
    - `/var/lib/chibi/chibi-yomi-int8.gguf` (`11,232,544` bytes, SHA-256: `340682bf27f951d72f36e963c93589c1267a05eaee698f82f9c539dc345feebc`)
    - `/var/lib/chibi/words.tsv` (`193,974` bytes, SHA-256: `81fe65501b38d1428b8b23b721163d4cd80a2add9789f30fa1b66f799c0e5c3e`)
- License text in container image: `/usr/share/licenses/bots/chibi/LICENSE` (SHA-256: `36dbd4235ba07efde1f88e70f553403b04a0d964892d21afbcdb28f41bcd3bd8`).
- Bundled as a static C ABI bridge (`libchibi_tts_c.a`) linked into `bots`; GGUF weights are memory-mapped on demand and unmapped when idle or when no voice channels are active.
