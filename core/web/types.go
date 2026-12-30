package web

import "context"

// WebSearchRequest is one search-capable backend's unit of work (dsh
// WebSearchRequest). One query per call; a consumer may issue several
// requests concurrently (the tool layer does this for multi-query inputs).
// MaxResults is enforced by the seam: providers return up to that many
// sources, and the seam truncates over-returns and flags `truncated`.
type WebSearchRequest struct {
	// Query is the user-visible search query.
	Query string
	// MaxResults bounds the returned sources; nil = no bound (the seam
	// will not truncate when nil, but the tool layer always sets one).
	MaxResults *int
}

// WebSearchSource is one citeable source (dsh WebSearchSource). URL is
// required; Title/Snippet/PublishedAt are optional because not every
// provider returns them (forcing adapters to invent them would make the
// seam lie). The tool layer renders Title with a hostname fallback.
type WebSearchSource struct {
	URL         string
	Title       *string
	Snippet     *string
	PublishedAt *string
}

// WebSearchResult is one search outcome (dsh WebSearchResult).
type WebSearchResult struct {
	// Content is the optional provider-generated answer/summary text. Exa
	// and DeepSeek return none; Perplexity returns a generated answer.
	// Nil when the provider does not generate one.
	Content *string
	// Sources is the portable citation shape, already truncated to
	// request.MaxResults by the seam.
	Sources []WebSearchSource
	// Truncated is true when the seam dropped sources to honor MaxResults.
	Truncated bool
}

// WebFetchRequest is one fetch-capable backend's unit of work (dsh
// WebFetchRequest). The request deliberately omits timeout/format/prompt
// controls: cancellation is a context.Context, while presentation and
// higher-level concerns belong outside safe retrieval.
type WebFetchRequest struct {
	URL string
}

// WebFetchBody is the decoded body of a fetched resource (dsh WebFetchBody,
// closed discriminated union). The provider decodes the kind; the tool
// layer renders it. New kinds are coordinated changes — go-harness ships
// the same two kinds as dsh for now.
type WebFetchBody struct {
	// Kind is "html" or "text".
	Kind string
	// Content is the decoded body, already truncated to maxBodyChars.
	Content string
}

// Body kinds (closed set; new kinds require a coordinated seam+tool change).
const (
	BodyKindHTML = "html"
	BodyKindText = "text"
)

// WebFetchResult is the normalized fetch outcome (dsh WebFetchResult). A
// non-2xx response is a result, not an error: the status code is part of
// the fetched resource's state. WebError is reserved for failures to
// safely retrieve or represent the resource.
type WebFetchResult struct {
	// URL is the final URL after allowed redirects (the request URL is in
	// the request). Empty when the provider short-circuited.
	URL string
	// StatusCode is the HTTP status of the final response.
	StatusCode int
	// Body is the decoded body, classified by the provider.
	Body WebFetchBody
	// Truncated is true when the provider capped the decoded body.
	Truncated bool
}

// WebSearchProvider is the search-capable backend interface (dsh
// WebSearchProvider). ID is the registry key and the configured-id
// selector. Available must be a cheap local check that does not make
// network calls; Search honors ctx for cancellation.
type WebSearchProvider interface {
	ID() string
	// Available reports whether the provider can serve a search now.
	// Must not make network calls; the seam re-checks on every call.
	Available() bool
	// Search runs one query through the provider, honoring ctx cancellation.
	Search(ctx context.Context, req WebSearchRequest) (WebSearchResult, error)
}

// WebFetchProvider is the fetch-capable backend interface (dsh
// WebFetchProvider). The contract is identical except for the operation.
type WebFetchProvider interface {
	ID() string
	Available() bool
	Fetch(ctx context.Context, req WebFetchRequest) (WebFetchResult, error)
}

// WebDownloadRequest is one download-capable backend's unit of work.
// Differs from WebFetchRequest in that the response body is written to
// the supplied file path (a destination the provider does NOT own —
// the tool layer resolves and validates it before reaching the seam)
// rather than returned inline. MaxBytes bounds the response body so a
// hostile or misconfigured server cannot exhaust disk; the provider
// truncates over-returns and flags `truncated` accordingly.
//
// dsh parity: no equivalent — web_download is a go-harness extension
// because dsh has no model-facing download tool. The seam is shaped to
// match WebFetchProvider so future providers (S3, etc.) can drop in.
type WebDownloadRequest struct {
	URL string
	// MaxBytes is the per-download byte cap. Zero means "use the
	// provider's configured default"; negative values are rejected.
	MaxBytes int64
	// FilePath is the absolute destination path the provider writes to.
	// The tool layer resolves the user-supplied path against the
	// session workspace before reaching the provider, so this is always
	// a fully-qualified path on a writable filesystem.
	FilePath string
}

// WebDownloadResult is one download outcome. A non-2xx response is a
// result, not an error: the status code is part of the resource's state.
// WebError is reserved for failures to safely retrieve or write.
type WebDownloadResult struct {
	// URL is the final URL after allowed redirects (the request URL is
	// in the request). Empty when the provider short-circuited.
	URL string
	// StatusCode is the HTTP status of the final response.
	StatusCode int
	// ContentType is the response Content-Type header (best-effort;
	// empty when the server omits it).
	ContentType string
	// BytesWritten is the number of bytes successfully written to
	// FilePath. May be less than the server-declared content length
	// when truncated=true.
	BytesWritten int64
	// Truncated is true when the response exceeded MaxBytes and was
	// cut short. The partial bytes may still be on disk (caller
	// decides whether to delete).
	Truncated bool
}

// WebDownloadProvider is the download-capable backend interface.
// Mirrors WebFetchProvider exactly: stable ID for selection, cheap
// Available check, and a Download method that honors ctx cancellation.
// Providers own the wire call + redirect loop + on-disk write; the
// tool layer owns destination path validation.
type WebDownloadProvider interface {
	ID() string
	// Available reports whether the provider can serve a download now.
	// Must not make network calls; the seam re-checks on every call.
	Available() bool
	// Download runs one request, honoring ctx cancellation. On success
	// the bytes are written to req.FilePath before returning. Cancellation
	// or size-cap violations surface as WebError; partial files may be
	// left on disk for the caller to clean up.
	Download(ctx context.Context, req WebDownloadRequest) (WebDownloadResult, error)
}
