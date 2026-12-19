# Third-Party Notices

This repository and its container image bundle or integrate the following third-party software, dictionaries, and acoustic voice models.

---

## Open JTalk / hts_engine API

- Packages: `open-jtalk` (Debian trixie)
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

## VOICEVOX (`ghcr.io/liry24/voicevox-go`)

- Deployed as a separate container service over Railway private networking (not bundled inside the `bots` image).
- Audio generated via VOICEVOX must follow the respective VOICEVOX character terms of use and include appropriate attribution (e.g., `VOICEVOX:ずんだもん`).
