# Vendored Management Center

This directory vendors the open-source CLIProxyAPI management center so the
panel version is controlled by this repository.

- Upstream repository: https://github.com/router-for-me/Cli-Proxy-API-Management-Center
- Imported commit: `706c7c6f3308c1b0cceb880eec092be911bf8a80`
- Imported on: 2026-11-18
- Management center release: `v1.28.1`
- Backend baseline: CLIProxyAPI `v8.0.77`, `a5e8f69e56309e1ef6d6872e667da81fdfbce2ce`
- License: MIT, see `LICENSE`

The Docker build runs `bun install --frozen-lockfile` and `bun run build`, then
copies the generated single-file `dist/index.html` into the CLIProxyAPI image
as `/CLIProxyAPI/static/management.html`.

The backend does not download or replace this file at runtime. Update this
directory deliberately, review the frontend changes, run its verification
commands, and deploy the resulting CLIProxyAPI commit.
