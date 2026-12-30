package sessioncontroller

import (
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"gocordis/cordis"

	"go-harness/core/attachment"
	attachmentlocal "go-harness/core/attachment-local"
	"go-harness/core/session"
)

func newUploadController(t *testing.T) (*Controller, *cordis.Context) {
	t.Helper()
	ctx := cordis.New()
	store, err := attachmentlocal.NewForTest(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctx.Provide(attachment.ServiceName, store, nil); err != nil {
		t.Fatal(err)
	}
	sessions := session.NewStore(ctx)
	sessions.Prepare("s1", session.PrepareOptions{})
	return &Controller{ctx: ctx, sessions: sessions}, ctx
}

// TestFileUploadStagesReceipt pins dsh FileUploadValue {receiptId, file}
// and the receipt → prompt binding (resolve, then retire).
func TestFileUploadStagesReceipt(t *testing.T) {
	sc, ctx := newUploadController(t)
	data := base64.StdEncoding.EncodeToString([]byte("hello, file\n"))
	v, rpcErr := sc.handleFileUpload(ctx, fileUploadReq{AgentID: "s1", Data: &data, Name: `C:\tmp\notes?.txt`})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	up := v.(fileUploadValue)
	if up.ReceiptID == "" || up.File.Name != "notes_.txt" || up.File.Bytes != 12 ||
		!strings.HasPrefix(up.File.AttachmentID, "sha256:") {
		t.Fatalf("upload value = %+v", up)
	}
	files := attachment.Files(attachment.Provider(ctx))
	path, err := files.FilePath(up.File)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "hello, file\n" {
		t.Fatalf("stored bytes = %q", raw)
	}

	parts := []attachment.PromptContentPart{{Type: "text", Text: "see"}, {Type: "file", ReceiptID: up.ReceiptID}}
	receipts, rpcErr := sc.resolvePromptFileReceipts("s1", parts)
	if rpcErr != nil || len(receipts) != 1 || parts[1].File == nil || *parts[1].File != up.File {
		t.Fatalf("resolve = %v %+v %+v", receipts, rpcErr, parts[1])
	}
	admitted, err := attachment.AdmitPromptContent(ctx.Std(), attachment.Provider(ctx), attachment.DefaultImageLimits(), parts)
	if err != nil || admitted[1].Type != "file" || admitted[1].File == nil {
		t.Fatalf("admitted = %+v err=%v", admitted, err)
	}

	// Receipts are per session, and retire once consumed.
	if _, rpcErr := sc.resolvePromptFileReceipts("other", []attachment.PromptContentPart{{Type: "file", ReceiptID: up.ReceiptID}}); rpcErr == nil || rpcErr.Code != "session/attachment-invalid" {
		t.Fatalf("cross-session receipt accepted: %+v", rpcErr)
	}
	sc.uploads.Retire("s1", receipts)
	if _, rpcErr := sc.resolvePromptFileReceipts("s1", []attachment.PromptContentPart{{Type: "file", ReceiptID: up.ReceiptID}}); rpcErr == nil {
		t.Fatal("retired receipt still resolves")
	}
}

func TestFileUploadRejects(t *testing.T) {
	sc, ctx := newUploadController(t)
	bad := "not base64!"
	if _, rpcErr := sc.handleFileUpload(ctx, fileUploadReq{AgentID: "s1", Data: &bad}); rpcErr == nil || rpcErr.Code != "session/attachment-invalid" {
		t.Fatalf("bad base64: %+v", rpcErr)
	}
	ok := base64.StdEncoding.EncodeToString([]byte("x"))
	if _, rpcErr := sc.handleFileUpload(ctx, fileUploadReq{AgentID: "missing", Data: &ok}); rpcErr == nil {
		t.Fatal("unknown session accepted")
	}
	// An empty file is a valid zero-byte upload.
	empty := ""
	v, rpcErr := sc.handleFileUpload(ctx, fileUploadReq{AgentID: "s1", Data: &empty})
	if rpcErr != nil || v.(fileUploadValue).File.Bytes != 0 || v.(fileUploadValue).File.Name != "file" {
		t.Fatalf("empty upload: %+v %+v", v, rpcErr)
	}
}

// TestFileReceiptPromptLifecycle pins dsh bindPrompt / observeSessionEvent /
// retirePrompt: a receipt stays staged while its prompt is queued, a
// refused prompt restores the prior binding, and the receipt retires only
// when the bound prompt reaches history or its queue occurrence is removed.
func TestFileReceiptPromptLifecycle(t *testing.T) {
	var r fileReceipts
	file := attachment.FileAttachmentRef{AttachmentID: "sha256:x", Name: "a.txt", Bytes: 1}
	a := r.stage("s1", file)
	b := r.stage("s1", file)

	// Refused prompt: the rollback leaves the receipt unbound.
	rollback := r.BindPrompt("s1", []string{a}, "req-refused")
	rollback()
	r.RetireRequest("s1", "req-refused")
	if _, ok := r.Resolve("s1", a); !ok {
		t.Fatal("rolled-back receipt retired with the refused prompt")
	}

	// Admitted (queued) prompt: still staged until observed.
	r.BindPrompt("s1", []string{a}, "req-1")
	if _, ok := r.Resolve("s1", a); !ok {
		t.Fatal("queued prompt's receipt retired before observation")
	}
	// Another request's history event retires nothing of req-1.
	r.RetireRequest("s1", userPromptRequestID(userMessageEvent("req-other")))
	if _, ok := r.Resolve("s1", a); !ok {
		t.Fatal("receipt retired by an unrelated prompt")
	}
	// The bound prompt reaches history.
	r.RetireRequest("s1", userPromptRequestID(userMessageEvent("req-1")))
	if _, ok := r.Resolve("s1", a); ok {
		t.Fatal("receipt still staged after its prompt reached history")
	}

	// Queue removal retires the removed prompt's receipts only.
	c := r.stage("s1", file)
	r.BindPrompt("s1", []string{b}, "req-2")
	r.RetireRequest("s1", "req-2")
	if _, ok := r.Resolve("s1", b); ok {
		t.Fatal("removed prompt's receipt still staged")
	}
	if _, ok := r.Resolve("s1", c); !ok {
		t.Fatal("unbound receipt retired with another prompt")
	}
	r.RetireRequest("s1", "")
	if _, ok := r.Resolve("s1", c); !ok {
		t.Fatal("empty request id retired an unbound receipt")
	}
}

func TestUserPromptRequestID(t *testing.T) {
	if got := userPromptRequestID(userMessageEvent("req-9")); got != "req-9" {
		t.Fatalf("user prompt rpcId = %q", got)
	}
	ev := userMessageEvent("req-9")
	ev.Data.(map[string]any)["source"] = map[string]any{"kind": "schedule", "rpcId": "req-9"}
	if got := userPromptRequestID(ev); got != "" {
		t.Fatalf("non-user source yielded %q", got)
	}
	ev = userMessageEvent("req-9")
	ev.Type = "assistant/message"
	if got := userPromptRequestID(ev); got != "" {
		t.Fatalf("non-user/message event yielded %q", got)
	}
}

func userMessageEvent(rpcID string) session.Event {
	return session.Event{Type: "user/message", Data: map[string]any{
		"role":   "user",
		"source": map[string]any{"kind": "user", "rpcId": rpcID},
	}}
}
