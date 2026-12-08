# Events protocol v1

The bridge announces new messages and connection changes to local clients, so that a client such as the pi-messaging-bridge Pi extension can notify the user without polling. Events carry identifiers and states only, never message text, names or files: a client that wants the content reads it with the existing read routes.

The bridge never acts on an event. Sending still requires an approval for every message ([approval protocol v1](approval-protocol-v1.md)).

## Route

`GET /api/events` on the local API (`127.0.0.1:8080`, or the port of an instance, shown as `api_port` by `status --json`), with the same rules as every other route: bearer token, `Host` equal to that address, no `Origin` or forwarding headers.

The response is `200` with `Content-Type: application/x-ndjson`: one JSON object per line, flushed as it happens, for as long as the connection stays open.

| Status | `error` | When |
|---|---|---|
| `401` / `403` | `unauthorized` | Missing or wrong token, or a browser or rebinding request |
| `429` | `busy` | Already 4 open streams |
| `503` | `offline` | The bridge is stopping |

## Events

The first line always reports the current state. Fields are exactly as listed.

| `type` | Fields | Sent when |
|---|---|---|
| `state` | `state` (`unpaired`, `connecting`, `online`, `offline`, `action_required`, `stopped`), `connected` (boolean) | First line, then whenever the state changes |
| `message` | `chat_jid`, `id`, `timestamp` (RFC 3339), `is_from_me` (boolean) | A live message (text or media) was stored, including the messages this bridge sent. Messages replayed by WhatsApp's history sync are not announced. Reactions and other messages the bridge does not store are not announced. |
| `ping` | – | Every 25 seconds without other events, so a client can detect a dead connection |

```
{"type":"state","state":"online","connected":true}
{"type":"message","chat_jid":"12025550123@s.whatsapp.net","id":"3EB0EXAMPLE","timestamp":"2026-12-08T10:00:00Z","is_from_me":false}
{"type":"ping"}
```

`chat_jid` and `id` are the same identifiers the read tools return, so `get_chat` or `list_messages` with `chat_jid` gives the content. Clients must ignore unknown event types and unknown fields; later versions only add them.

## Delivery

- Events are not stored or replayed. A client that was disconnected misses what happened meanwhile and catches up with the read tools after it reconnects.
- The first `state` line is the latest state: no older state follows it.
- A client that does not read fast enough (64 pending events) is disconnected instead of slowing the bridge down; its pending events are dropped. It reconnects and catches up the same way.
- When the bridge stops, every stream ends.
