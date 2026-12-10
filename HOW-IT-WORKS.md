# How `nextjs-recon` works

A complete walkthrough of what the tool does internally, why it works, and what it looks like on real targets. Written for people who want to understand the mechanism, not just run the binary.

---

## Table of contents

1. [The problem this tool solves](#1-the-problem-this-tool-solves)
2. [Background: how Next.js ships code to the browser](#2-background-how-nextjs-ships-code-to-the-browser)
3. [Pages Router vs App Router — why it matters for recon](#3-pages-router-vs-app-router--why-it-matters-for-recon)
4. [The end-to-end pipeline](#4-the-end-to-end-pipeline)
5. [The clever bit: webpack runtime reconstruction](#5-the-clever-bit-webpack-runtime-reconstruction)
6. [Real example: sensai.hyperverge.org](#6-real-example-sensaihypervergeorg)
7. [Real example: purpleyou.in](#7-real-example-purpleyouin)
8. [Why it runs fast](#8-why-it-runs-fast)
9. [What it can't do](#9-what-it-cant-do)

---

## 1. The problem this tool solves

Modern Next.js apps ship dozens to hundreds of JavaScript files to the browser. Inside those files are the actual instructions for everything the app does — every API call, every internal route, every backend host, every form submission.

For a security engineer, those JS files are a goldmine. They contain:

- The full list of API endpoints the frontend talks to
- The backend host(s) the app calls (often on a sibling subdomain like `api.target.com`)
- Internal route paths the user might never click their way to
- Sometimes hardcoded secrets, tokens, or keys

But extracting this information by hand is awful:

- Production code is minified — variable names mangled into `e`, `n`, `r`
- Many JS files are loaded **lazily** — they don't appear until the user navigates somewhere
- Files can be hosted on CDN subdomains (`static.example.com`) that generic crawlers miss
- Sites can have hundreds of chunks; reading them one at a time is impractical

`nextjs-recon` automates this. Point it at a URL, it pulls every JS file the app would ever load (including the lazy ones), runs regex-based extractors over each file, and gives you back a clean list of endpoints, URLs, and secrets — usually in under three seconds.

---

## 2. Background: how Next.js ships code to the browser

A Next.js page load looks like this from the browser's perspective:

```
1. GET /                          → HTML (with React markup pre-rendered)
2. GET /_next/static/chunks/main-abc.js     → core framework
3. GET /_next/static/chunks/webpack-def.js  → webpack runtime
4. GET /_next/static/chunks/app/layout-ghi.js → page layout
5. GET /_next/static/chunks/app/page-jkl.js   → the homepage component
6. (more chunks for any code split by routes/components)
```

Every JS file lives under `/_next/static/chunks/`. The folder structure inside `chunks/` is a hint about what the file does:

- `chunks/main-*.js` — Next.js framework code
- `chunks/webpack-*.js` — webpack's runtime (matters a lot, see [section 5](#5-the-clever-bit-webpack-runtime-reconstruction))
- `chunks/app/<path>/page-*.js` — App Router page component for `/path`
- `chunks/app/<path>/layout-*.js` — layout for routes under `/path`
- `chunks/pages/<path>.js` — Pages Router pages (older convention)
- `chunks/<number>-<hash>.js` — utility chunks shared across routes

Knowing this naming convention is half the battle. The tool exploits it heavily.

---

## 3. Pages Router vs App Router — why it matters for recon

Next.js has two routing systems and they expose information to the browser very differently. This affects what recon techniques work.

### Pages Router (legacy, 2016–)

When you load a Pages Router site, two convenient globals are attached to `window`:

```js
window.__NEXT_DATA__       // current page data, buildId, etc.
window.__BUILD_MANIFEST    // map of every route → chunks needed for it
```

The route enumeration trick is a one-liner in DevTools:

```js
console.log(__BUILD_MANIFEST.sortedPages.join('\n'))
// Outputs every route: /, /about, /blog/[slug], /api/login, /admin, ...
```

This worked because the manifest **had** to be in the browser — the client-side router needs it to know what to prefetch.

### App Router (current, 2022–)

App Router replaced this with React Server Components and streaming. The route map is no longer a clean global:

```js
typeof __BUILD_MANIFEST  // "undefined" — gone
typeof __NEXT_DATA__     // sometimes still there, often not
window.__next_f          // exists, but it's a streaming payload, not a route list
```

Manual recon via DevTools largely stops working on App Router. **This is the case `nextjs-recon` was built to handle.**

### The one thing both routers share

Regardless of router, **the JS chunk files have to be downloadable**. The browser physically has to fetch them. So if you operate at the chunk-file level — not the browser-global level — you have an information source neither router can hide.

That's what the tool does.

---

## 4. The end-to-end pipeline

Here's exactly what happens when you run `./nextjs-recon -u https://target.com -live`.

### Step 1 — Fetch the HTML

A single HTTP GET to the target. The response body is the HTML the browser would see.

The tool extracts:
- The `<script id="__NEXT_DATA__">` block (if present) → parses out `buildId`
- Every `<script src="…">` tag → seed JS candidate
- Every `<link rel="preload" as="script">` tag → seed JS candidate
- Any literal `"static/chunks/…js"` string elsewhere in the HTML

If a `buildId` was found, three synthetic URLs are added:

```
/_next/static/<buildId>/_buildManifest.js
/_next/static/<buildId>/_ssgManifest.js
/_next/static/<buildId>/_middlewareManifest.js
```

These don't appear in the HTML but Next.js ships them at known paths — good source of route info on Pages Router and some App Router builds.

App Router/Turbopack builds may not emit `__NEXT_DATA__` or a usable build
manifest. The initial HTML and seed bundles are therefore also scanned for
navigation hints such as `href="/dashboard"`, `router.push("/dashboard")`,
and `router.replace("/dashboard")`. Those paths are queued as extra entry
pages by default.

### Step 2 — Filter candidates by allowed host

Not every JS URL in the HTML is one we want. Analytics, fonts, embedded widgets — drop them. The filter (`allowedAssetHost`) keeps a URL only if:

- It's on the same host as the target, OR
- It's on a sibling subdomain (last two labels match: `static.example.com` for `example.com`), OR
- Its path contains `/_next/static/` or `/_next/data/` (regardless of host — catches CDN-fronted bundles)

The CDN heuristic is why this tool works on sites like `capital.com` where chunks live on `static.capital.com`. Generic same-host filters reject these.

### Step 3 — Worker-pool fetch

The filtered seed URLs go into a concurrent worker pool (25 workers by default). Each worker reads URLs off a channel, does an HTTP GET, and stores the body in a shared map.

Key tuning:
- TLS connections are reused aggressively (`MaxIdleConnsPerHost: 50`) — most chunks are on one host, so one TLS handshake serves dozens of fetches
- Per-request timeout (15s default), 25 MiB body cap, redirect cap of 5
- Failures and 4xx/5xx are logged to stderr but never block the rest

For a typical site with ~50 chunks, this entire step takes ~1 second.

### Step 4 — Discover more chunks (depth-2 recursion)

Now the tool has the JS *bodies* in memory. Each body is scanned for **references to more chunks**, in two ways:

**(a) Direct references** — literal strings like `"static/chunks/foo.js"` or `'/_next/static/chunks/bar.js'` that appear inside JS code.

**(b) Webpack runtime reconstruction** — see [section 5](#5-the-clever-bit-webpack-runtime-reconstruction). This is where most lazy chunks come from.

New chunk URLs are added to a visited-set, fetched (worker pool again), and the loop continues until no new chunks appear or `-depth` is hit (default 2).

### Step 5 — Multi-route crawling (optional)

If the user passed `-routes "/admin,/login"`, each of those routes is fetched as HTML, seed JS is discovered from each, and added to the pool. With the default `-auto-routes=true`, the same pass also crawls route hints found in the initial HTML and seed JS. Use `-auto-routes=false` to disable this behavior.

Plus: if `_buildManifest.js` was accessible, the tool parses every `"/route": [` key out of it and crawls those routes too. Dynamic routes (`/post/[id]`) are skipped — we can't fill in real values.

This catches chunks that only ship when the user navigates to certain pages.

### Step 6 — Sourcemap fetching (default on)

For every JS file in the pool, the tool tries `<chunk>.js.map`. When a sourcemap is exposed and parses, the tool extracts:

```json
{
  "sources": ["src/api/login.ts", "src/components/Header.tsx", ...],
  "sourcesContent": ["// original source of login.ts...", ...]
}
```

Each `(sources[i], sourcesContent[i])` pair is added back to the analyzer pool as a synthetic source `<mapURL>#<originalPath>`. The regex extractors then run against **original un-minified code** with real identifier names — vastly cleaner results when available.

(Production builds usually don't expose sourcemaps. When they do, it's a free quality jump.)

### Step 7 — Analyze every JS body

Now the tool has every JS body — seeds, lazy chunks, sourcemap-derived original sources. Time to extract findings.

This runs in parallel: one goroutine per JS body, capped at 16 in-flight via a semaphore. Inside each goroutine, four regex passes scan the body:

**API path extractor (`reAPIPath`)** — quoted strings starting with `/api`, `/v1`, `/graphql`, `/rest`, `/rpc`, `/gql`. High signal — these are almost always real API endpoints.

**Path-like extractor (`rePathLike`)** — generic `/foo/bar` paths with at least one slash-deep segment. Filtered by a "looks like an endpoint" word list (auth, user, login, search, checkout, etc.) to keep noise down.

**Full URL extractor (`reFullURL`)** — `https?://…` URLs. Filtered by:
- Same-host keeps automatically
- Sibling subdomain keeps automatically (catches `api.target.com`)
- "Looks like an API host" patterns keep (`api.`, `-api.`, `backend.`, `graphql`, etc.)
- Otherwise dropped (unless `-all-hosts` is set)
- Known noise hosts always dropped (`google-analytics.com`, `googletagmanager.com`, fonts, social CDNs)

**Composed API calls** — template literals such as ``fetch(`${API_BASE}/project-stats`)`` are scanned separately. If an API base URL is present in any fetched bundle, the suffix is joined to that base and reported as a full API endpoint.

**Secret extractor** — 11 regex patterns for known credential formats:

| Pattern | Catches |
|---|---|
| `AKIA[0-9A-Z]{16}` | AWS access keys |
| `AIza[0-9A-Za-z_\-]{35}` | Google API keys |
| `gh[pousr]_…` | GitHub personal access tokens |
| `sk_live_…`, `pk_live_…` | Stripe keys |
| `xox[baprs]-…` | Slack tokens |
| `eyJ….eyJ….…` | JWTs |
| `AAAA….:…` | Firebase server keys |
| `-----BEGIN … PRIVATE KEY-----` | PEM private keys |
| `"type":\s*"service_account"` | GCP service account JSON markers |
| `(api_key|secret|token)\s*[:=]\s*"…"` | Generic key/token assignments |

Each finding is recorded as `Finding{Source, Endpoint, Kind}` so we know which JS file it came from.

### Step 8 — Dedupe and emit

Findings are deduped globally by `(kind, endpoint)` — the same endpoint discovered in 5 chunks shows once, with all 5 sources listed (if `-s` is set).

Output goes out as either:
- Text summary (default) — buckets for API endpoints, External URLs, Possible secrets
- Live stream (`-live`) — color-coded findings as they're discovered
- JSON (`-json`) — structured report for piping into other tools

---

## 5. The clever bit: webpack runtime reconstruction

This deserves its own section because it's the part that makes the tool meaningfully better than alternatives.

### The problem

When Next.js code-splits a lazy-loaded route, the chunk doesn't appear in the initial HTML. The browser only fetches it when the user navigates there, via webpack's `__webpack_require__.e(chunkId)` function.

So if you only parse the HTML, you miss every route the user hasn't clicked yet. On a typical Next.js app, that's 50-80% of the JS files.

A headless browser would catch these by actually navigating. But that's slow and brittle. We want something better.

### The insight

Webpack's runtime contains a function that builds chunk URLs **on demand** from data tables embedded right in the runtime file. It looks roughly like:

```js
// Inside chunks/webpack-xxx.js — every Next.js app has this
__webpack_require__.u = function(e) {
  return "static/chunks/"
       + ({"123":"app/admin","456":"app/dashboard",…}[e] || e)  // prefix map
       + "."
       + {"123":"a1b2c3d4e5f6","456":"abc123def456",…}[e]        // hash map
       + ".js"
}
```

This function is webpack's recipe for constructing chunk URLs at runtime. **It contains every chunk ID, every route prefix, every content hash** — frozen in static JS that we already downloaded.

If we parse those two maps, we can reconstruct every chunk URL the runtime would ever build — without executing any JavaScript.

### How `extractWebpackChunks` does it

```go
// Find the function definition
marker := find(body, ".u=function") or ".u=e=>" or ".u=(e)=>" or ".u=function(e)"

// Take a window from the marker to the next runtime field
end := find next ".miniCssF=" or ".g=function" or ".g=()" or ".o=("
window := body[marker:end]

// Extract every `id:"value"` pair in that window
entries := regex `(\d+):"([A-Za-z0-9_\-]+)"` over window

// Classify by string length:
//   length >= 12 → it's a content hash (12+ hex chars)
//   length <= 10 → it's a route prefix ("app/admin")
for id, value := range entries {
    if len(value) >= 12: hashMap[id] = value
    else:                prefixMap[id] = value
}

// Reconstruct URLs
for id, hash := range hashMap {
    if prefix, ok := prefixMap[id]; ok {
        emit "static/chunks/" + prefix + "." + hash + ".js"
    } else {
        emit "static/chunks/" + id + "." + hash + ".js"
    }
}
```

It's a small parser — maybe 50 lines of Go — but it pays off enormously.

### What it gains in practice

On sensai.hyperverge.org (full walkthrough in next section):
- HTML alone: **11 chunks**
- HTML + webpack runtime reconstruction: **35 chunks**

That's the difference between seeing a third of the app and seeing all of it.

---

## 6. Real example: sensai.hyperverge.org

A live walkthrough. Sensai is an App Router Next.js app — a coding/learning platform.

### Command

```bash
./nextjs-recon -u https://sensai.hyperverge.org -live -s
```

### What happens, step by step

**Step 1 — fetch HTML**

The tool GETs `https://sensai.hyperverge.org` and parses it. The HTML contains 11 `<script>` and preload tags pointing to JS chunks. All on the same host (no CDN).

```
[*] Fetching https://sensai.hyperverge.org
[*] Discovered 11 seed JS candidates
```

**Step 2 — fetch the 11 seed chunks concurrently**

25 workers, but only 11 jobs. Done in well under a second. The 11 files include:
- `chunks/main-app-…js` (Next.js framework)
- `chunks/webpack-…js` (webpack runtime — critical for next step)
- `chunks/app/layout-…js` (root layout)
- `chunks/app/login/page-…js` (the login page component)
- `chunks/app/global-error-…js` (error boundary)
- A few utility chunks (`894-…`, `1038-…`, `6489-…`, etc.)

**Step 3 — parse webpack runtime for more chunks**

The tool finds the `__webpack_require__.u` function inside `chunks/webpack-…js`. Parses the prefix-map and hash-map. Reconstructs URLs for **24 more chunks** that weren't referenced anywhere in the HTML:

```
chunks/7616.b1acfc9dcd10080f.js
chunks/4779.02e4414e6a7967c0.js
chunks/9501.cf386ac633c39f36.js
... (21 more)
```

These are lazy chunks for routes like `/school/admin/*`, `/chat/*`, `/ai/chat`, the file upload feature, etc.

```
[*] Depth 2: fetching 24 new chunks
```

**Step 4 — analyze 35 JS files**

The 11 seed chunks plus 24 reconstructed chunks = 35 files. The analyzer runs four regex passes over each.

```
[*] Analyzing 35 JS files
```

**Step 5 — findings stream in**

```
[api] /api/auth/signin?           ← chunks/6489-…js
[api] /api/integrations/fetchPageBlocks ← chunks/9501.cf386ac633c39f36.js
[api] /api/integrations/fetchPage?token= ← chunks/9501.cf386ac633c39f36.js
[api] /api/integrations/fetchPages?token= ← chunks/9501.cf386ac633c39f36.js
[api] /api/code/submit            ← chunks/926.a55632a97cf3eb48.js
[api] /api/code/status?token=     ← chunks/926.a55632a97cf3eb48.js
[url] https://sensai-api.hyperverge.org ← chunks/1443.156213ee376e20ff.js
[url] https://api.notion.com      ← chunks/7969.3feef81ad9ded650.js
[url] http://localhost:3000/api/auth ← chunks/6489-…js
[pth] /school/admin/:id           ← chunks/main-app-…js
[pth] /school/admin/:id/courses/:courseId ← chunks/main-app-…js
[pth] /chat/?userId=              ← chunks/7616.b1acfc9dcd10080f.js
[pth] /file/upload-local          ← chunks/1443.156213ee376e20ff.js
... (21 more)
[*] Done. 35 JS files, 21 endpoints, 4 URLs, 0 secrets
```

### What this run revealed

- **Sibling backend host: `sensai-api.hyperverge.org`** — the actual API server, which generic same-host recon would have missed entirely.
- **A Notion integration**: `api.notion.com/v1/oauth/authorize` — the app connects user content to Notion pages.
- **Code execution feature**: `/api/code/submit` and `/api/code/status?token=` — a sandbox that compiles user code.
- **Admin interface**: `/school/admin/*` routes existed without any UI link from the homepage. Discovered purely from chunk content.
- **Developer leak**: `http://localhost:3000/api/auth` — a dev URL accidentally shipped in production. Low-impact but a sign of build hygiene issues.

### What manual DevTools recon would have missed

If you'd opened DevTools on sensai and run `__BUILD_MANIFEST.sortedPages`, you'd get a ReferenceError — App Router doesn't expose it. You'd have to manually trawl the Network tab, click into each chunk, and ctrl-F for paths. The tool replaces that ~30 minute task with 3 seconds.

The 11 → 35 chunk jump from webpack reconstruction is the difference between "I see the login page" and "I see the entire admin panel, code execution sandbox, Notion integration, and backend host."

---

## 7. Real example: purpleyou.in

A smaller App Router site — purpleyou.in is an e-commerce frontend. Good example of a clean, security-conscious deployment.

### Command

```bash
./nextjs-recon -u https://www.purpleyou.in
```

(Default mode — quiet, summary at the end.)

### Output

```
[+] Target:           https://www.purpleyou.in
[+] JS files fetched: 15

[+] API endpoints (13):
    /cart/items
    /cart/items/${r}
    /cart/items/${r}?userId=${e}
    /newsletter/subscribe
    /products/${e.slug}
    /products/${e}
    /products/${r}
    /products/${t}
    /users/${e}/addresses
    /users/auth
    /users/update-user-details
    /wishlist/items
    /wishlist/items/${t}?userId=${e}

[+] External URLs (1):
    https://purple-one-service.vercel.app/api/v1
```

### Reading the output

**13 API endpoints**: The app talks to a backend via routes like `/cart/items`, `/wishlist/items/{id}?userId={uid}`, `/users/auth`. These are template-literal-interpolated paths from the JS bundle — `${r}`, `${e}` are placeholders for variables the original code would fill in.

**The backend host**: `https://purple-one-service.vercel.app/api/v1` — this is the *real* API server. The frontend is on `purpleyou.in`, but the actual product/cart/user logic lives on this Vercel-hosted backend service.

**No secrets**: The `[!] Possible secrets` block isn't printed. The site doesn't leak any of the 11 patterns the tool scans for. Good security posture.

### Why this is the most valuable single finding

The sibling backend host is the recon goldmine. Without the tool, you'd have:
- Clicked through the website
- Watched the Network tab as you added items to cart
- Eventually noticed requests going to `purple-one-service.vercel.app`

With the tool, you have it in 3 seconds. You can now point your follow-up recon at `purple-one-service.vercel.app/api/v1` directly — feed the 13 endpoint patterns into a tool like ffuf to probe each one.

### What you can do next

```bash
# Probe the discovered backend
./nextjs-recon -u https://purple-one-service.vercel.app -live
# (Probably empty — the backend isn't a Next.js app — but worth checking)

# Or feed the endpoints into ffuf with realistic IDs
./nextjs-recon -u https://www.purpleyou.in -json | \
  jq -r '.apiEndpoints[]' | \
  sed 's/\${[a-z]}/1/g' | \  # replace ${r} placeholders with test values
  while read path; do
    curl -s -o /dev/null -w "%{http_code} $path\n" "https://purple-one-service.vercel.app$path"
  done
```

---

## 8. Why it runs fast

Most Next.js sites take 1-3 seconds to fully scan. Speed comes from:

**Pure Go, compiled binary** — no Node, no Python, no interpreter startup. Just exec the binary and go.

**Connection reuse** — `MaxIdleConnsPerHost: 50`. Almost all chunks come from one host, so one TLS handshake serves dozens of HTTP fetches. This is the single biggest speed win — without it, 50 chunks would mean 50 TLS handshakes, easily 5+ seconds of overhead.

**I/O concurrency** — 25 parallel HTTP workers. A site with 200 chunks finishes in roughly the time of fetching 8 chunks serially.

**CPU concurrency** — regex analysis runs across 16 goroutines in parallel. Helps when chunks are large.

**No JavaScript execution** — everything is static parsing over raw bodies. Skipping a headless browser saves ~3-5 seconds of startup per scan and avoids all the flakiness of browser automation.

**Bounded work** — response body cap (25 MiB), recursion depth cap (2), redirect cap (5), per-request timeout. No single bad URL can stall the pipeline.

**Cheap dedup** — `map[string]bool` everywhere, never a quadratic scan.

A typical run profile:
- HTML fetch: ~200ms
- Concurrent JS chunk fetch (35 files): ~800ms
- Webpack runtime parse: ~5ms
- Sourcemap attempts (35 × .map fetches, mostly 404): ~400ms
- Regex analysis (35 chunks in parallel): ~150ms
- Output: instant

Total: ~1.5 seconds.

---

## 9. What it can't do

Honest limits — these are out of scope and won't be added casually:

| Limitation | Reason |
|---|---|
| Non-Next.js sites | Whole tool is built around `/_next/` conventions. Useless on Nuxt, Remix, plain Vite. |
| Sites behind Cloudflare / Akamai bot challenges | HTML fetch returns 403 or a challenge page — no chunks to analyze. Observed on doordash.com. |
| Auth-walled apps | Only the public landing page is reachable. Internal chunks need session cookies (not supported). |
| Obfuscated/encrypted chunks | Regex over heavily-obfuscated code finds less. AST parsing would be more robust but adds significant complexity. |
| Runtime-only secrets | If a chunk fetches a key from an API at runtime, the key isn't in the chunk. The tool sees the API call, not the value. |
| Service-worker-only loaded JS | If chunks are loaded via a service worker that fetches from elsewhere, the tool doesn't follow that. |
| Routes that ship no client JS | Pure server-rendered pages with no interactivity won't appear as chunks. The tool sees nothing. |

For the use case it's designed for — finding the attack surface of a Next.js application from outside — it's effective. For anything else, use the right tool.

---

## TL;DR mental model

Strip every browser-side abstraction away and you're left with one fact: **a Next.js app must download its JavaScript chunks to function**. Those chunks contain everything the app does. The tool's job is to discover all those chunks (including lazy ones webpack would only build at runtime), pull them down, and read what's inside.

That's it. The webpack runtime reconstruction is the only clever piece — everything else is fast HTTP and disciplined regex.

The Pages Router / App Router difference doesn't matter to the tool. It operates one level below where the routers differ, at the chunk-file layer, which both routers must expose.
