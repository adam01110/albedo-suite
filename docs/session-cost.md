# Session token cost

The CLI footer shows the session-wide cost in USD to the right of cached
tokens, for every provider: the provider-billed cost of each request where
upstream recorded one, otherwise its catalog-rate estimate. The session list
shows the same figure for each session,
left of its last-activity age; `—` marks a session it cannot price, and lists
narrower than 40 columns omit the column. The right end of the session screen's
title shows `total $12.34`, the estimate over every stored session, including
archived and child sessions; `≥` marks a lower bound that leaves out sessions it
cannot price. An estimated request is priced at catalog rates,
not from an invoice or account balance; subscription, promotional, negotiated and
provider-specific billing may differ. Amounts use upstream's charge format:
two decimals from a dollar, three from a cent, four from a ten-thousandth, and
`<$0.0001` below that; the list column drops cents that do not fit its eight
cells.

A request whose provider reported its cost counts that figure instead of an
estimate: upstream records it in the ledger's `cost` column and shows it as
`usage.spent`, preferring the charged amount, then a plan's counted amount, then
a list price. Every other request is estimated at catalog rates, so
`session_cost_usd` and `total_cost` are the best-known cost, `null` (or left out
of `total_cost` as partial) only for a request that has neither.

The estimate uses the durable request ledger, including tool-loop calls,
compaction summaries, background warmups and metered failed attempts. Failed
attempts the provider rejected without reporting usage, such as 429 and 5xx
responses, cost nothing and leave the total known. It survives
resume and includes requests from earlier models and providers in the session.
It excludes child sessions, which have their own totals.

Prices come from the existing models.dev cache, read through
`albedo_models_dev` when the daemon includes it; a daemon built without that
package prices nothing, so unreported requests stay unknown. Cached reads, cache writes and
long-context tiers are priced separately. Each request is priced by its profile
name, then by the catalog provider serving its endpoint (Anthropic, OpenAI,
OpenRouter, OpenCode Zen or OpenCode Go), then by the model vendor's public API,
so renamed profiles and models many providers resell still resolve. Claude, Codex,
Zed and OpenCode Go are subscription transports and prefer the public API rate
over subscription catalog rates, including zero rates. OpenCode Go's
GLM, Kimi and MiniMax models resolve to ZAI, Moonshot AI and MiniMax API prices;
model ID case differences do not prevent a match. Other providers retain their
own catalog rates.

Ambiguous prices, a successful request without token usage or an unavailable
catalog display
`cost n/a`, never an invented zero. Older trimmed catalogs need `/reload models`
to acquire pricing fields. Parsed indexes from before pricing support are
rebuilt automatically; reloading is still necessary if prices were already
removed from the cached JSON.

No provider billing endpoint is queried. The session status resource, full
snapshot and live usage events carry the same nullable `session_cost_usd` field
inside `usage`. Session summaries in `GET /sessions` pages and the full session
resource carry it at the top level; a list page prices all its sessions with one
ledger read. Estimates are cached per session in the ledger's
`suite_session_costs` table, keyed by the catalog revision, so a read prices only
requests recorded since the cached estimate; a catalog refresh or a session
that lost requests is priced again from its first request. The first page of
every `GET /sessions` listing also carries `total_cost` (`usd` and `partial`),
computed over the whole ledger regardless of the listing's filters.

`usage.spent` remains unchanged in the HTTP API and events.
`test/proptest/events_delta_prop.gleam` checks that the costed usage event
encodes as upstream's usage event plus the estimate.

## Display currency

Set `ALBEDO_CURRENCY` to an ISO 4217 code, such as `EUR`, to show the footer,
session list, session total and `/status` spent amount in that currency. With
Home Manager, set `programs.albedo.environment.ALBEDO_CURRENCY = "EUR";`. The
daemon and HTTP API keep pricing in USD; only the CLI converts.

The CLI converts at the European Central Bank's daily euro reference rates
(`eurofxref-daily.xml`), cross-rated through the published USD rate. It caches
the feed at `$XDG_CACHE_HOME/albedo/ecb-eurofxref-daily.xml` and fetches it
again in the background when the cache is older than 12 hours; the ECB
publishes once each working day. Until a rate is known, after a failed fetch
with no cache, and for a code the ECB does not publish, amounts stay in USD
with `$`. `EUR`, `GBP` and `JPY` show `€`, `£` and `¥`; other codes show
the code and a space, such as `CHF 1.20`. An unset value, `USD` or anything
that is not three letters keeps USD without fetching. The converted amount is
still a catalog-rate estimate, not what a card statement shows. The web UI is
unchanged.
