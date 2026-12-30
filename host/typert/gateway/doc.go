// Package typertgateway is the carrier for the dsh four-quadrant RPC
// envelope and the Typert stream mux. It owns:
//
//   - POST /api/<method>  — legacy RpcMethod dispatch (4-quadrant envelope).
//   - POST /api/respond   — client-response lane for answerable server-requests.
//   - /api/events.mux     — backward-compat SSE/WS downlink for legacy
//     frontends (session event firehose). New frontends only consume
//     /api/remote.mux.
//   - /api/events.host    — backward-compat host-event downlink.
//   - /api/remote.mux     — Typert stream mux (open/cancel/item/error/end +
//     $events ready frame). New dsh-client-connection transport.
//
// Aligns with dsh @deepseek-ai/dsh-typert-gateway.
//
// P0-1 scope:
//   - relocate existing host/apiproxy envelope + trust + events + stream
//     code into this package with no behavior change.
//   - expose Register(method, Handler) for controllers to declare
//     endpoints, and RegisterStream(endpoint, StreamHandlerFn) for stream
//     Remotes.
//
// Out of scope (P0-2+):
//   - replace per-handler json.Unmarshal with schema-driven validation.
//   - drop /api/events.{mux,host} once legacy frontends are gone.
package typertgateway

// Identity is a placeholder for the gateway's canonical name as a cordis
// service. Used by controllers to inject the gateway via
// cordis.GetAs[*Gateway](ctx, "typertGateway").
const ServiceName = "typertGateway"

// Identity is a placeholder for the registry's canonical name.
const RegistryServiceName = "typertRegistry"

// Identity is a placeholder for the catalog's canonical name.
const CatalogServiceName = "typertCatalog"
