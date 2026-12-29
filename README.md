# Setu

**A gateway between your applications and LLM providers. Providers fail. Your app keeps going, and every reply is billed once.**

[![Setu launch video: a provider goes down, and another one answers](docs/launch.gif)](docs/launch.mp4)

*Preview without sound. Click it for the full video with sound.*

## About

An app that calls an LLM provider directly goes down with it, and a script in a loop can spend the whole month's money overnight. Setu sits in between and fixes both.

- **It switches providers.** If one fails before its reply starts, the next one answers. The app doesn't notice.
- **Budgets hold.** The highest possible cost is reserved before a request is sent, so requests that arrive together can't overspend.
- **Usage adds up.** Every request ends up in the ledger exactly once, even when a database, a queue or a gateway is killed in the middle.
- **Easy to add.** It speaks the OpenAI chat API, with streaming. Change the address and the key, and keep your code.

Setu is Sanskrit for bridge. **Status:** alpha. See [Limits](#limits).

## How it works

```mermaid
flowchart LR
    A["Your app"] -->|"OpenAI chat API"| S["Setu"]
    S --> P1["First provider"]
    S -.->|"if it fails"| P2["Next provider"]
    S <-->|"reserve the cost"| R[("Redis<br/>budgets")]
    S -->|"usage event"| N["NATS JetStream"]
    N --> L["Ledger writer"]
    L -->|"1. save once"| D[("PostgreSQL<br/>ledger")]
    L -->|"2. settle"| R
```

The ledger writer runs inside every Setu process.

```mermaid
sequenceDiagram
    participant A as App
    participant S as Setu
    participant R as Redis
    participant P as Provider
    participant N as NATS
    participant L as Ledger
    A->>S: Chat request
    S->>R: Reserve the highest possible cost
    alt budget too small
        S-->>A: 402
    else reserved
        S->>P: Send
        P-->>S: Reply and token count
        S-->>A: Reply
        S->>N: Usage event
        N->>L: Save, ignored if already there
        L->>R: Replace the reservation with the real cost
    end
```

### What happens when something fails

| Failure | Result |
|---|---|
| A provider fails before the reply starts | The next provider answers. After 5 failures in a row the provider is skipped for 15 seconds |
| A provider fails in the middle of a stream | The stream ends with an error and is billed for what arrived. Another model would continue with different text, so Setu does not switch here |
| The app disconnects | Setu reads the reply to the end, because only then does the provider say what it cost |
| PostgreSQL is down | Known keys keep working for up to 10 minutes. Usage waits in NATS |
| Redis or NATS is down | New requests get a 503. Without them Setu can't check a budget or record usage |
| Suraksha is down, if you use it | New requests get a 503. Without it, Setu never asks |
| Setu is killed | Its open requests are charged what was reserved, and marked as lost |

The failure test breaks all of these on purpose, except the disconnecting app and Suraksha, which has its own test.

## Results

`TestFailures` runs two gateways with real PostgreSQL, Redis and NATS. The providers are fake, so that the exact cost of each reply is known. 30 clients send requests while the test kills a provider, PostgreSQL, NATS, Redis and a gateway, one after the other. Then it compares what each client received with the ledger. One run in December 2026:

| | |
|---|---|
| Complete replies | 8,979, each in the ledger once with the exact cost |
| Streams cut off | 26, all open when something was killed |
| Refused | 5,198, while Redis, NATS or a gateway was down |
| Requests refused because PostgreSQL was down | 0 |
| 200 requests at once on a budget of $0.005 | 6 answered, 194 refused, not overspent |

What Setu adds to each request, against a fake provider that answers in 20 ms:

| Clients | | Requests/s | p50 | p95 | p99 |
|---|---|---|---|---|---|
| 50 | Direct | 2,323 | 21.3 ms | 23.4 ms | 25.2 ms |
| 50 | Through Setu | 1,738 | 27.8 ms | 35.5 ms | 40.7 ms |
| 400 | Direct | 13,212 | 25.1 ms | | 90.9 ms |
| 400 | Through Setu | 7,800 | 47.6 ms | 84.9 ms | 127.6 ms |

Measured on one laptop (Intel i7-9750H) that also ran the clients, the providers and all services.

## Quick start

You need Docker and one model: an Anthropic API key, or a local OpenAI-compatible server such as [llama.cpp](https://github.com/ggml-org/llama.cpp).

```bash
cp .env.example .env    # fill in the password, and your API key if you have one
docker compose up --build -d
docker compose exec setu /setu keys create -user me -budget 5    # prints your key
```

```bash
curl localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer $SETU_KEY" -H "Content-Type: application/json" \
  -d '{"model": "claude", "messages": [{"role": "user", "content": "Hello"}]}'
```

The model `local` expects llama.cpp on port 8081 of your computer. It must listen on an address that Docker can reach, not only on `127.0.0.1`.

## Models and providers

Models are set in [`config.json`](config.json). Targets are tried in order, so this model uses Claude and falls back to your own server:

```json
"assistant": {
  "max_output_tokens": 2048,
  "targets": [
    { "provider": "anthropic", "model": "claude-opus-5-6", "input_usd_per_million": 4, "output_usd_per_million": 20 },
    { "provider": "local", "model": "qwen2.5-1.5b-instruct", "input_usd_per_million": 0, "output_usd_per_million": 0 }
  ]
}
```

**OpenAI** is ready but has no model yet. Set `OPENAI_API_KEY` in `.env`, then add a model with a target that has `"provider": "openai"`, the model name and its current prices.

Any other server that speaks the OpenAI chat API works too: add it under `providers` with `"type": "openai"`, its `base_url`, and the name of the variable that holds its key. In Docker, also pass that variable on in `docker-compose.yml`. Restart Setu after a change. A target whose key is missing is left out, and Setu says so when it starts.

## Admin panel

Set `SETU_ADMIN_KEY` in `.env` (at least 24 characters) and open <http://localhost:8080/admin/>. It shows spending per day, model and provider, creates and revokes keys, changes budgets, and lists every request. Without the key the panel is off.

## Works with

Setu is complete on its own. These connections are optional and off by default:

```mermaid
flowchart LR
    D["Daksha<br/>answers from your documents"] -.->|"optional"| S["Setu"]
    X["Any app with an OpenAI client"] --> S
    S -.->|"optional: may this user<br/>use this model?"| K["Suraksha<br/>allow or block"]
    S --> M["Models"]
```

| Project | Without the connection | With it | If the other side is down |
|---|---|---|---|
| [Daksha](https://github.com/Pannagaperumal/Daksha-dev) | Talks to its local model directly | Sends its chat through Setu | Daksha shows an error. It never switches to another model on its own |
| [Suraksha](https://github.com/Pannagaperumal/Suraksha) | Setu checks only keys and budgets | Suraksha's policies decide who may use which model, and how much one request may cost | Requests are refused |

**Add Suraksha.** Fill in the two Suraksha keys in `.env`, then:

```bash
docker compose -f docker-compose.yml -f docker-compose.suraksha.yml up --build -d
```

The rules are in [`policies/models.yaml`](policies/models.yaml). To use a Suraksha that already runs, set `SURAKSHA_URL` and `SURAKSHA_API_KEY` for Setu instead.

**Start everything with one command.** With Daksha set up in a folder next to this one:

```bash
./system.sh
```

It starts Suraksha, Setu, the local models and Daksha, and makes the keys they need. The request ID is the same in Daksha's log, Setu's ledger and Suraksha's audit log, so you can follow one question through all of them.

## API

| Request | Key | Purpose |
|---|---|---|
| `POST /v1/chat/completions` | User | Chat, with or without streaming |
| `GET /v1/models` | User | The models you can use |
| `GET /v1/usage` | User | This month's usage and budget |
| `GET /metrics` | None | Prometheus metrics |
| `GET /healthz`, `GET /readyz` | None | Is it running, can it take requests |

Every reply carries `X-Request-Id`, the ID in the ledger, and `X-Setu-Provider`.

## Limits

- **Text only.** The price of an image can't be known before the request, so it can't be reserved.
- **Requests can be 256 KB at most**, and fields that Setu doesn't know are refused, because some of them change the price.
- **Claude targets don't take tools** or other fields without a direct match. Such requests go to the model's other targets, or are refused.
- **Prices come from your config.** If a provider changes them, update the file.
- **A small budget can refuse a request it could have paid for**, because the highest possible cost is reserved. A lower `max_tokens` helps.
- **Each process pauses providers on its own.** Several gateways don't share this.
- **`/metrics` needs no key.** Don't expose it to the internet.
- **Tested with one real model**, Qwen2.5 1.5B on llama.cpp. No cloud provider has been called yet.
- **A chat doesn't wait for a person.** If Suraksha answers "ask a person", the request is refused.
- **There are no database migrations yet.**

## Development

```bash
go vet ./... && go test -race ./...                    # no Docker needed
go test -count=1 -tags e2e -v -run TestFailures ./test          # needs Docker
go test -count=1 -tags e2e -v -run TestLoad ./test              # the speed table
```

## License

[MIT](LICENSE)
