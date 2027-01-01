# Does a browser need SSE to watch Kubernetes?

This explains why krm-foyer offers both krm-stream's gateway (SSE) and native watches, and
what each asks of a page. To choose one, read [watches](../watches.md).

## The short answer

**No.** A browser can read either format with `fetch`. The hard part is keeping a
complete, usable resource view across interruptions and concurrent edits. Changing
SSE framing does not solve that work.

krm-stream is useful, but not because of SSE. Its value is in two places that
have nothing to do with the wire format:

- **In the browser:** a store that stays correct across reconnects and missed deletes,
  plus the editor (drafts, three-way merge, conflicts, guarded saves). Both of its
  connectors feed it: `connectResourceStream` for the gateway and `connectNativeWatch` for
  `/k8s`.
- **On the server:** named projections, Secret redaction with change revisions,
  suppression of updates outside the selected view, and shared watches with a revocation
  bound. A native watch has none of these.

So SSE stays as the gateway's encoding. It is a small, conventional framing layer with an
existing implementation and conformance corpus, and nothing has shown a benefit from replacing
it. Choosing the native watch must be explicit: a page must never fall back silently from a
redacted stream to native objects.

## The two wires, side by side

The same ConfigMap, first as the Kubernetes API server sends it through `/k8s`, then as
krm-stream sends it through `/stream/v1`.

**Native watch.** A request to the API server, through krm-foyer's proxy:

```http
GET /k8s/api/v1/namespaces/app/configmaps?watch=1&sendInitialEvents=true&resourceVersionMatch=NotOlderThan&allowWatchBookmarks=true
```

The response is `application/json`, chunked, one JSON object per line:

```json
{"type":"ADDED","object":{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"app-config","namespace":"app","uid":"cm-app-0001","resourceVersion":"1001","managedFields":[…]},"data":{"replicas":"3"}}}
{"type":"BOOKMARK","object":{"kind":"ConfigMap","apiVersion":"v1","metadata":{"resourceVersion":"1001","annotations":{"k8s.io/initial-events-end":"true"}}}}
{"type":"MODIFIED","object":{…,"metadata":{…,"resourceVersion":"1002"},"data":{"replicas":"5"}}}
```

**krm-stream.** A request to the gateway:

```http
GET /stream/v1?version=v1&resource=configmaps&namespace=app
```

The response is `text/event-stream`:

```text
: connection 1

data: {"seq":1,"type":"reset","target":"demo","scope":{…},"projection":"krm-full/v1"}

data: {"seq":2,"type":"added","object":{…,"metadata":{"name":"app-config","uid":"cm-app-0001","resourceVersion":"1001"},"data":{"replicas":"3"}},"redacted":[]}

data: {"seq":3,"type":"synced"}

data: {"seq":4,"type":"modified","object":{…,"data":{"replicas":"5"}},"redacted":[]}
```

They are almost a translation of each other:

| Kubernetes watch | krm-stream | Difference |
|---|---|---|
| (request with `sendInitialEvents=true`) | `reset` | krm-stream says it explicitly |
| `ADDED` / `MODIFIED` | `added` / `modified` | the object is projected; updates with an unchanged visible view may be suppressed |
| `DELETED` | `deleted` | an identity instead of the last object |
| `BOOKMARK` with `k8s.io/initial-events-end` | `synced` | same meaning |
| other `BOOKMARK`s | no equivalent checkpoint on the wire | bookmarks advance upstream progress; SSE comments independently keep the downstream connection active |
| `ERROR` with a `Status` (410 Gone …) | `error` with a small code vocabulary | krm-stream classifies terminal or retryable |
| (none) | `seq` | lets the client detect a gap in the gateway's own output |

The SSE features that would make SSE more than framing are deliberately unused:
krm-stream's [spec](https://github.com/ConfigButler/krm-stream/blob/main/spec/v1.md)
forbids `id:` lines and `Last-Event-ID` resume, and no event names are used.

## Why it felt as if SSE were needed

SSE came from Voter, where a whole audience's phones watch one object. The idea that carried
the weight was one upstream watch for all of them, and that still holds: it is the gateway's
job, whatever the framing. The other reasons were each true for some design, and none holds
for krm-foyer as built.

| The reason | What actually holds |
|---|---|
| "`EventSource` cannot read a Kubernetes watch." | `fetch` reads either streamed body, and both of krm-stream's connectors use it. |
| "`EventSource` cannot send a bearer token." | True, and irrelevant behind a backend: krm-foyer's session cookie goes with every same-origin `fetch`, and `/k8s` attaches the user's token on the server. The token never reaches the browser on either path. |
| "The API server does not allow cross-origin browser requests." | No API-server CORS configuration is needed for either path: the browser talks to same-origin krm-foyer. |
| "The browser handles SSE reconnects for you." | Only with `EventSource`, which does it badly ([below](#where-it-lets-a-real-application-down)). The connectors manage recovery and retry hints themselves. |
| "Proxies and the 6-connections-per-host limit treat SSE better." | The connection limit applies to every long response alike; HTTP/2 lifts it for both. The `text/event-stream` type does help a little: some proxies and compression middleware recognise it and do not buffer. |
| "Idle connections get cut." | The gateway sends SSE heartbeat comments. Ordinary Kubernetes bookmarks have no guaranteed interval or delivery and are not a reliable heartbeat. Both clients need recovery. |

## What a native watch asks of its client

The API server gives a correct stream of changes. Keeping a correct copy from it is the
client's job, which `client-go` calls a reflector. In a browser `connectNativeWatch` does it:

```mermaid
sequenceDiagram
  participant P as Page (connectNativeWatch)
  participant K as API server (via /k8s)
  P->>K: list
  K-->>P: items, resourceVersion
  P->>K: watch, resourceVersion=<the list's>
  K-->>P: ADDED / MODIFIED / DELETED / BOOKMARK … (each resourceVersion remembered)
  K--xP: connection ends (timeout, network, krm-foyer's bound)
  P->>K: watch, resourceVersion=<last seen>
  Note over P: resume, while history is retained
  K-->>P: 410 Gone (history compacted)
  P->>K: list
  Note over P: a fresh snapshot, pruned when it is complete
```

The rules a correct reader follows, for anyone who writes another:

1. Split the body into lines, keeping a partial line until the next chunk.
2. Key objects by `metadata.uid`, never by name, so a recreated object does not inherit
   an old one's state.
3. Resume only from a complete snapshot. If it ended early, start it again.
4. After that, remember the `resourceVersion` of the last event or bookmark applied, and
   resume from it with bounded backoff when the response ends.
5. On 410 Gone, at opening or as an `ERROR` event, start a fresh snapshot. Keep the old
   objects until it completes, then remove every object it did not send. That is how a
   delete missed during the gap disappears.
6. Report 401 and 403 as terminal for this connection, both as opening HTTP statuses
   and in-stream `ERROR` events. A later login can start a new connection.

Resuming avoids a full snapshot while the checkpoint is retained. A browser that reconnects
to the gateway always receives a new one.

### Its limits

- **The collection has to fit in one list.** The connector sends no `limit`, and refuses an
  answer that has a `continue` token, for good. The list is a response like any other, so
  krm-foyer's [response bound](../bounds.md#response-bytes) applies to it.
- **It lists, then watches.** It does not use Kubernetes' streaming lists
  (`sendInitialEvents`), which aggregated APIs may refuse.
- **The page gets the object as it is**, Secret values and `managedFields` included, and every
  update to it. Each tab is a watch of its own at the API server.

### Why `/k8s` does not check a native save

krm-stream offers a host `gateway.ValidateNativeMergePatch`, which refuses a merge patch that
lacks its preconditions or touches Kubernetes' own metadata. krm-foyer does not run it.
`/k8s` is the Kubernetes API with the user's token and nothing more, and refusing a `PATCH`
that RBAC allows would be the second set of rules the [design](../design.md#access) avoids. It
would protect nothing either: the user can send that patch without the store. The preconditions
are the page's to send: `captureSave` returns the `uid` and `resourceVersion` the user last saw
beside the patch, and the page puts both in the patch's `metadata`, as `saveNote` in the
[hello example](../../examples/hello/web/app.js) does. The API server then enforces them. A page
that sends the patch alone can overwrite a change made in the meantime.

## Is `EventSource` a nice interface for frontenders?

It is useful when its request and recovery behavior fit the application. It sits one
level below the live-resource interface considered here.

### Why it appeals

- **Three lines, built in, no library.**
  [`new EventSource(url)`](https://developer.mozilla.org/en-US/docs/Web/API/EventSource/EventSource),
  then [`onmessage`](https://developer.mozilla.org/en-US/docs/Web/API/EventSource/message_event).
  It looks great on a slide.
- **It reconnects by itself**, and sends cookies: same-origin always, cross-origin with
  `withCredentials`.
- **DevTools shows each message** in an EventStream tab of the request.
- **Frontenders know SSE already,** mostly from LLM APIs, which stream their answers as
  SSE. They read those with `fetch`, though, because `EventSource` cannot `POST` or set a
  header.

MDN's [Using server-sent events](https://developer.mozilla.org/en-US/docs/Web/API/Server-sent_events/Using_server-sent_events)
is the friendly introduction; the
[WHATWG HTML standard](https://html.spec.whatwg.org/multipage/server-sent-events.html)
has the exact rules quoted below.

### Where it lets a real application down

- **Errors carry no information.** The
  [`error` event](https://developer.mozilla.org/en-US/docs/Web/API/EventSource/error_event)
  is a plain `Event`: no status code, no response body, no `Retry-After`. All a page can
  see is [`readyState`](https://developer.mozilla.org/en-US/docs/Web/API/EventSource/readyState).
- **What happens next depends on things the page cannot see.** Per the standard:
  - A response that is not `200`, or not `text/event-stream`, **fails the connection for
    good.** That covers 401 and 403, which is right, but also a 503 during a deploy,
    which the page then has to notice and reopen itself, without knowing which it was.
  - A network error, or the end of a stream that opened fine, **reconnects** after the
    "reconnection time": browser-defined, settable by the server with a `retry:` line.
    Backoff is optional for the browser, and the page has no retry budget.
  - So a gateway that refuses in band (a `200` stream carrying an error event, then
    closed) gets reconnected to, over and over, from every open tab.
  - `204 No Content` is the explicit stop-reconnecting response; the other failure
    statuses above also fail the connection.
- **The request is fixed:** `GET` only, no headers, no body. A bearer token cannot be
  sent ([MDN](https://developer.mozilla.org/en-US/docs/Web/API/EventSource)).
- **The connection limit:** over HTTP/1.1 a browser opens at most six connections per
  origin, and every open `EventSource` holds one. MDN warns about this on the
  `EventSource` page; HTTP/2 lifts it. (It applies to a streaming `fetch` just the same.)
- **The popular workaround replaces it.** Microsoft's
  [`fetch-event-source`](https://github.com/Azure/fetch-event-source) is SSE parsing on
  top of `fetch`, written because of the limits above. krm-stream's connector reads its
  streams with `fetch` for the same reasons.

### The `fetch` version, for comparison

Everything `EventSource` hides, `fetch` exposes:
[`Response.status`](https://developer.mozilla.org/en-US/docs/Web/API/Response/status),
the headers, the body of a refusal, and the stream itself through
[`Response.body`](https://developer.mozilla.org/en-US/docs/Web/API/Response/body)
([using readable streams](https://developer.mozilla.org/en-US/docs/Web/API/Streams_API/Using_readable_streams),
[`TextDecoderStream`](https://developer.mozilla.org/en-US/docs/Web/API/TextDecoderStream)).
Cookies follow [`credentials`](https://developer.mozilla.org/en-US/docs/Web/API/RequestInit#credentials),
`same-origin` by default. Cancellation is an
[`AbortController`](https://developer.mozilla.org/en-US/docs/Web/API/AbortController).
The price is that reconnecting, backoff and line splitting are the page's job, or a
library's.

## What frontenders actually want: a live value

A frontender does not want a stream of events. They want a value that stays correct:
"give me these notes, keep them current, tell me when they change, and let me edit one
without losing what I typed." `EventSource` and `fetch` are both one level below that.

### `onSnapshot` and its relatives

Firestore's [`onSnapshot`](https://firebase.google.com/docs/firestore/query-data/listen)
is the best-known shape:

```js
const stop = onSnapshot(query(collection(db, 'notes'), where('team', '==', 'a')), { includeMetadataChanges: true }, (snap) => {
  render(snap.docs);                    // the whole current result, every time
  for (const change of snap.docChanges()) animate(change.type, change.doc); // added | modified | removed
  showSaving(snap.metadata.hasPendingWrites); // local edits not yet confirmed
  showCached(snap.metadata.fromCache);        // cache-sourced, not proof of being offline
});
```

What makes it pleasant is not the transport (Firestore uses its own), but four promises:

1. **The callback always gets the complete current state,** not a delta to apply.
2. **It also says what changed,** for animation and highlighting.
3. **It says whether the data is confirmed:** `fromCache` and `hasPendingWrites`.
4. **Unsubscribing is one function call.**

krm-stream addresses related UI needs, but these are comparisons, not equivalent APIs:

| `onSnapshot` | krm-stream |
|---|---|
| `snap.docs` | `store.ids()` + `store.server(uid)` |
| `docChanges()` | the `StreamChange` returned per event: `uid`, `added`, `flashed`, `structural` |
| `metadata.fromCache` | synchronization/connection state helps describe freshness; it is not a persistent offline-cache contract |
| `metadata.hasPendingWrites` | a dirty draft is unsaved intent, not an in-flight write; save lifecycle needs separate state |
| local writes appear at once ("latency compensation") | local draft and authoritative resource remain separate; reconcile write receipts and watch observations with guards |
| `unsubscribe()` | `connection.close()` and the store's unsubscribe |

The separation helps when controllers and other people change an object while the
page edits it, and admission may reject or rewrite a save. Optimistic UI can also be
honest about pending writes, as Firestore's metadata shows. The desired frontend
contract distinguishes dirty drafts, submitting, accepted writes, observed state and
domain completion. A watch echo alone is not a general proof of a particular save:
another update may already have superseded it, and suppression may omit a no-op.

Others in the same family:

- **Supabase Realtime**
  ([Postgres changes](https://supabase.com/docs/guides/realtime/postgres-changes))
  supplies change notifications, not a complete synchronized query result. Combining
  a query with subscriptions needs a reconciliation strategy; simply loading rows
  then subscribing leaves a gap. Kubernetes streaming lists provide an explicit
  snapshot boundary in the change stream.
- **ElectricSQL** ([HTTP API](https://electric-sql.com/docs/api/http)) syncs a "shape"
  as an initial snapshot plus a log, resumed from an offset: very close to Kubernetes'
  list plus watch from a `resourceVersion`.

### Is there an open standard?

Not for the part that matters. The pieces around it are standardized; the contract in
the middle is not.

| Layer | Standards | Status |
|---|---|---|
| Transport | [SSE](https://html.spec.whatwg.org/multipage/server-sent-events.html) (WHATWG), [WebSocket](https://www.rfc-editor.org/rfc/rfc6455) (RFC 6455), [Fetch](https://fetch.spec.whatwg.org/) and [Streams](https://streams.spec.whatwg.org/) (WHATWG), [WebTransport](https://www.w3.org/TR/webtransport/) (W3C draft) | Mature, except WebTransport |
| Change format | [JSON Patch](https://www.rfc-editor.org/rfc/rfc6902) (RFC 6902), [JSON Merge Patch](https://www.rfc-editor.org/rfc/rfc7396) (RFC 7396) | Mature; Kubernetes accepts both for writes |
| Event envelope | [CloudEvents](https://cloudevents.io/) (CNCF) | Mature, but describes single events, not state |
| Query subscriptions | GraphQL [subscriptions](https://spec.graphql.org/October2021/#sec-Subscription) | The operation is specified; the transport (`graphql-ws`, `graphql-sse`) and "live queries" are not |
| **Snapshot, then changes, then resume or resnapshot** | [Braid-HTTP](https://datatracker.ietf.org/doc/draft-toomim-httpbis-braid-http/) | An individual IETF Internet-Draft, not adopted by a working group |
| Reactive values in JavaScript | [TC39 Signals](https://github.com/tc39/proposal-signals), [WICG Observable](https://github.com/WICG/observable) | Proposals: Signals is at stage 1; Observable is incubating in WICG |

So every product (Firestore, Supabase, Electric, Convex, Replicache) defines its own
sync contract. Of the openly documented ones, Kubernetes'
[list and watch](https://kubernetes.io/docs/reference/using-api/api-concepts/#efficient-detection-of-changes)
is one of the most precise: versioned changes, bookmarks, a defined "too old, start
again" (410 Gone), and since
[streaming lists](https://kubernetes.io/docs/reference/using-api/api-concepts/#streaming-lists)
a snapshot boundary in the same stream. krm-stream builds on that model and adds its
own declared view, suppression, redaction and recovery contract.

For krm-stream this points to a clear target: its store, wrapped in a framework hook,
should feel like `onSnapshot`. The Vue example's `useLiveResource` is already shaped
that way. If TC39 Signals land, the store is a natural thing to expose as one.
