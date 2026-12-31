# CategorizeTasks

A Go webhook (Vercel) that mimics Notion's "auto-fill": when the title or
description of a database page changes, it asks Claude Haiku 5.5 for an option
for each configured field and fills in those `select` / `multi_select`
properties.

## How it works

1. Notion sends `page.created` / `page.properties_updated` to `/api/webhook`.
2. The handler validates the signature (`X-Notion-Signature`, HMAC-SHA256 with
   the `verification_token`).
3. It fetches the page. On `properties_updated`, it only continues if the title
   or the description is in `updated_properties`. This also prevents loops,
   because our own write to the category generates an event that lists only the
   category.
4. It reads the options of each field straight from the database (data source)
   schema. To change the options, just edit them in Notion. Each option's
   description, if there is one, is also sent to the model.
5. If `MONGODB_URI` is set, it compares what it is about to send with the last
   classification of that page. When the title, the description and the options
   are the same and the page still has the chosen options, it stops here without
   calling the model. If MongoDB cannot be read, it classifies as usual.
6. It makes **one** call to `claude-haiku-5-5` for all fields, with structured
   output (one `enum` per field), so every answer is always a valid option.
7. It writes, in a single request, only the fields whose value changed. A value
   filled in by hand is overwritten the next time the title or description is
   edited.

A field that does not exist, is not `select`/`multi_select` or has no options is
logged and skipped; the others are filled in as usual.

Temporary failures (429/5xx, timeout) return 503, and Notion redelivers the
event. Configuration errors are logged and answered with 200, so that Notion
does not keep redelivering.

## Setup

1. **Notion integration:** create one at
   <https://www.notion.so/profile/integrations>, copy the token and share the
   database with it (`...` > Connections).
2. **Database:** it needs a title, optionally a text property for the
   description, and one or more `select` or `multi_select` properties with their
   options. In a `multi_select`, the page ends up with only the chosen option
   (the other values are replaced). The names go in
   [`NOTION_DESCRIPTION_PROPERTY` and `NOTION_CATEGORY_PROPERTY`](#environment-variables).
3. **Deploy:**
   ```bash
   vercel link
   vercel env add NOTION_TOKEN
   vercel env add ANTHROPIC_API_KEY
   vercel env add NOTION_CATEGORY_PROPERTY  # e.g. Task Type,Task Cost,Priority
   vercel env add NOTION_DESCRIPTION_PROPERTY
   vercel env add NOTION_FALLBACK_CATEGORY  # optional
   vercel env add NOTION_DATABASE_ID        # optional
   vercel --prod
   ```
4. **Webhook:** in the integration's *Webhooks* tab, create a subscription to
   `https://<your-app>.vercel.app/api/webhook` with the events `page.created`
   and `page.properties_updated`.
5. **Verification:** Notion sends a `verification_token`, which shows up in the
   logs (`vercel logs` or the dashboard) as `notion verification_token: ...`.
   Paste the token into Notion to activate the subscription and save it as a
   secret:
   ```bash
   vercel env add NOTION_WEBHOOK_SECRET
   vercel --prod
   ```
   Until this variable exists, every event is rejected with 401. Only the
   verification request is accepted.

   Once it exists, an unsigned `verification_token` is also rejected and does
   not appear in the logs. To verify again (new subscription or *Resend token*),
   remove the variable and redeploy first:
   ```bash
   vercel env rm NOTION_WEBHOOK_SECRET production && vercel --prod
   ```

## Environment variables

| Variable | Required | Default | Purpose |
| --- | --- | --- | --- |
| `NOTION_TOKEN` | yes | | Notion integration secret. |
| `ANTHROPIC_API_KEY` | yes | | Anthropic API key. |
| `NOTION_CATEGORY_PROPERTY` | yes | | `select` / `multi_select` fields to fill in, comma-separated (names cannot contain commas). |
| `NOTION_DESCRIPTION_PROPERTY` | no | | Text property that describes the page. Changing it triggers classification (as does the title). Without it, only the title is used. |
| `NOTION_FALLBACK_CATEGORY` | no | | Option written when the model finds no fit or returns an invalid answer. Only applies to fields that have this option. |
| `NOTION_DATABASE_ID` | no | | If set, only pages from this database are processed. |
| `NOTION_WEBHOOK_SECRET` | yes, after verification | | Notion's `verification_token`. Without it, every event is rejected. |
| `WEBHOOK_PAUSED` | no | | `true` drops events (see [Pause](#pause)). |
| `DRY_RUN` | no | | `true` turns on [dry-run mode](#dry-run-only-count-tokens). |
| `MONGODB_URI` | no | | Remembers the last classification of each page, to skip unchanged ones. Without it, every event is classified. |
| `MONGODB_DB` | no | `categorize` | MongoDB database. |
| `MONGODB_PAGES_COLLECTION` | no | `pages` | MongoDB collection. It gets a TTL index, so use one that holds nothing else. |

MongoDB holds one document per page: a hash of the input, the chosen options
and when they were saved. The webhook creates a TTL index on `ts`, so a page
not classified for 90 days is deleted. Its next event is simply classified
again. Token usage is not stored; see the logs or the Anthropic Console.

Property names must match the ones in Notion exactly (case and accents matter).
On Vercel, changing a variable only takes effect after a redeploy
(`vercel --prod`).

## Dry run: only count tokens

With `DRY_RUN=true`, the webhook **does not call Haiku to classify and does not
write to Notion**. It only makes the free `count_tokens` call and logs the
usage estimate. Use it to check how much classifying your pages would cost
before turning it on for real.

- Input tokens are exact (they come from `count_tokens`).
- Output tokens are estimated, since the classification does not run.
- Nothing is saved to MongoDB.

```bash
vercel env add DRY_RUN production   # value: true
vercel --prod
# to classify for real:
vercel env rm DRY_RUN production && vercel --prod
```

## Pause

With `WEBHOOK_PAUSED=true`, the webhook answers 200 and drops events, without
calling Notion or the model. Events received during this period are lost (they
are not queued). On Vercel, the variable only takes effect after a redeploy:

```bash
vercel env add WEBHOOK_PAUSED production   # value: true
vercel --prod
# to resume:
vercel env rm WEBHOOK_PAUSED production && vercel --prod
```

## Local development

```bash
cp .env.example .env   # fill it in
set -a; . ./.env; set +a
go run ./cmd/local     # http://localhost:8080/api/webhook
ngrok http 8080        # public URL for Notion
go test ./...
```

## License

[MIT](LICENSE)
