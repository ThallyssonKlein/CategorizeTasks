# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

Go webhook (Vercel Function) that mimics Notion's "auto-fill": when a database page's title or Description changes, it asks Claude Haiku (`claude-haiku-5-5`) to pick an option for each property listed in `NOTION_CATEGORY_PROPERTY` (comma-separated `select`/`multi_select` names) and writes them. README.md (setup, deploy, pause) holds the details.

## Commands

```bash
go build ./...
go test ./...                                  # add -race (see project rules)
go test ./pkg/webhook -run TestName            # single test
set -a; . ./.env; set +a; go run ./cmd/local   # local server on :8080/api/webhook (use ngrok for Notion)
vercel --prod                                  # deploy; env var changes only apply after a redeploy
```

## Architecture

- `api/webhook.go`: thin Vercel entrypoint (`Handler`) delegating to `pkg/webhook`. `cmd/local` runs the same handler locally.
- `pkg/webhook/handler.go`: the whole flow. Verify the HMAC signature (`X-Notion-Signature`; fails closed: without `NOTION_WEBHOOK_SECRET` every event gets 401, and only then is the `verification_token` request accepted and logged), then pause/dry-run checks, fetch the page, run the anti-loop filter (`touches()`), read each property's options (in parallel with the page's saved state), skip if nothing changed, classify (one call for all properties), and write the changed ones in one PATCH. No property or option name is hardcoded; an unusable property is logged and skipped.
  - Anti-loop: on `page.properties_updated`, only proceed if `updated_properties` contains the title or Description property ID. Our own write is therefore ignored.
  - Unchanged input: skip the call when `classifier.InputHash` matches the saved state of the page and the page still holds its `categories` (so a failed write or a manual change is classified again). A fallback written after `ErrBadAnswer` saves an empty hash, so it is retried. Lookup errors only log.
  - Transient failures (429/5xx/timeout) return 503 so Notion redelivers. Config errors are logged and return 200 to stop retries.
  - `WEBHOOK_PAUSED=true` returns 200 and drops events. They are not queued.
  - Fallback: a "no fit" answer or `ErrBadAnswer` writes `NOTION_FALLBACK_CATEGORY`, only on properties that already have that option (writing an unknown name would create it). Unset disables it.
- `pkg/classifier`: `Classify` calls Haiku with structured output (one `enum` per property, under neutral `field_N` keys). `Estimate` only calls `count_tokens`. Input tokens are exact and output tokens are estimated.
- `pkg/notion/client.go`: minimal hand-written HTTP client (`Notion-Version: 2026-03-11`) with rate limit and retry on 429/503.
- `pkg/state`: one MongoDB document per page (page ID as `_id`: input hash, chosen options, `ts`) in the `pages` collection, which the client gives a 90-day TTL index. Failures only log. It is disabled without `MONGODB_URI`. Token usage is only logged, not stored.

Options are not in the code. They come from the select options (and option descriptions) in the Notion data source schema on every event.

`DRY_RUN=true` skips Haiku and the Notion write and logs estimated usage only.

## Project rules

`.claude/rules/concurrency/` is mandatory. Run independent work in parallel with `errgroup` and bound it with `SetLimit` and a named constant. Throttle every external API with one shared `golang.org/x/time/rate` limiter created in the client constructor. Honor 429 and `Retry-After`, with bounded retries that also pass through the limiter. Pass `context.Context` first and never use fire-and-forget goroutines.
