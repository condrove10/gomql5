# Tools

| Tool | Method | Version | Reason |
|---|---|---|---|
| gomql5/novnc:local | Local image, Debian packages | noVNC 1:1.6.0-2, websockify 0.12.0 | Browser access to the terminal |
| gomql5/netcap:local | Local image, Debian package | tcpdump, trixie | Recording requested by the user |
| gopls | Found on host, not installed here | v0.24.0 (2026-12-02; was v0.23.0) | Go structure queries |
| tree-sitter | Found on host (nvm node v24.19.0 global) | grammars: go, javascript, python, typescript, tsx | Go structure cross-check |
| shellcheck | Found on host (/usr/bin) | - | Shell checks |

Missing: bash and perl tree-sitter grammars, a shell language server. Not installed in AFK mode: `git grep` on given paths is used for shell and MQL5.

| go | Host `/usr/local/go` (upgraded outside this repo) | go1.27.5 (2026-12-10; was go1.26.5) | Module requires go 1.27.0 |
