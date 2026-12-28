# Glimmer Gateway

An on-demand gateway for a Windows PC running Muse Glimmer 1.5 through Basalt. The Go server forwards OpenAI and Anthropic requests to a compatible Windows helper. It has no cloud fallback, model weights, prompt logs or tool execution. It requires the companion helper API described below. A standalone Basalt server does not implement these controls.

## Umbrel

Install **Glimmer** from the [Calvin community store](https://github.com/CalvinWalzel/umbrel-community-app-store). Use a trusted HTTPS connection to Umbrel. Open the dashboard and unlock it with the app password Umbrel displays. Configuration is stored under the app data directory. Protect backups because they include the API keys.

1. Enter the helper's private IPv4 address. For LAN addresses, paste the helper's public PEM certificate with that address in its Subject Alternative Name. Keep the private key on Windows. The gateway verifies the certificate using the supplied trust anchor. A Tailscale address without a certificate uses HTTP inside Tailscale and requires an actual Tailscale route.
2. Enter two different random keys of at least 32 characters. The helper key must match Windows. Give only the client key to inference clients. Blank fields retain saved keys. Changing the destination requires re-entering the helper key.
3. Optionally enter the wired MAC and subnet broadcast for Wake-on-LAN. Both can stay empty. A separate restricted process uses the host network for sending magic packets. It accepts requests on a private Unix socket, validates the broadcast against the host interfaces and never receives credentials.
4. Save, then check the connection while the PC is awake. This performs an authenticated status check without waking the machine or starting a model. Overview refreshes show the last observed state. Counters reset on save or restart.

On Umbrel's shared Docker network, use `http://calvin-glimmer_server_1:18081/v1` for OpenAI, or omit `/v1` for Anthropic clients that append it. Select model `glimmer`. Use Bearer authentication or `x-api-key`. The app serves its dashboard on a separate port behind Umbrel login. Do not publish the container ports to the Internet.

## Helper contract

Windows listens on port 18082 and only permits its gateway peer. The gateway sends the helper key as a Bearer token. GET `/control/status` returns the current state via the `X-Glimmer-State` header. POST `/control/ready` ensures the model is loaded and must return HTTP 200 and state `ready` before inference starts. State `gaming` blocks requests with HTTP 503. A dial failure can send one wake packet for a group of waiting requests. The gateway never automatically replays inference.

The helper accepts JSON POSTs at `/v1/chat/completions`, `/v1/completions`, `/v1/responses`, `/v1/messages` and `/v1/messages/count_tokens`. SSE and cancellation pass through. The 32 MiB body limit and 12 concurrent request ceiling include waiting clients. GET `/health`, `/v1/models`, `/v1/models/glimmer` and `/status` are served locally. Only health is unauthenticated when configured.

## Development

Use Go 1.26 or newer. Run `go test ./...` and `go vet ./...`. To exercise the dashboard with temporary storage, set `GLIMMER_PREVIEW=1` and run `go test -run TestLocalPreview -timeout 6m`. The five-minute loopback preview on port 18188 accepts the password `preview-only`. Use synthetic settings only.

The Dockerfile builds a static binary. The Umbrel services use commands `app` and `wake`. With no command the binary runs the standalone gateway. That mode uses the environment variables in `.env.example` and the two mounted key files, with no dashboard. It supports loopback or Tailscale helper addresses. The included standalone Compose example expects a locally loaded image tagged `glimmer-gateway:trial`.

Before testing wake, coordinate with anyone using the Windows computer. The gateway contains no command to put the PC to sleep.
