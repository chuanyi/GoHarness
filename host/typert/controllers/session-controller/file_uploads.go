package sessioncontroller

// fileUploads (dsh @deepseek-ai/dsh-client-file-upload host half): stage a
// browser file for one session and hand back an opaque receipt that a
// later session.prompt content part {type:"file", receiptId} consumes.
//
//   - fileUploads.upload(agentId, {data, name?}) — exact bytes, base64;
//   - POST /api/session/uploadFileBinary?sessionId=&name= — the streaming
//     route the web client uses for Blobs (application/octet-stream body,
//     200 + {ok, value | error} JSON).
//
// Bytes are stored verbatim by the attachment store (FileStore); receipts
// live in memory per session and retire once the prompt carrying them is
// observed in history or removed from the queue (see fileReceipts).

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"gocordis/cordis"

	"go-harness/core/attachment"
	"go-harness/core/session"
	gateway "go-harness/host/typert/gateway"
)

// FileUploadPath is dsh FILE_UPLOAD_PATH.
const FileUploadPath = "/api/session/uploadFileBinary"

type fileUploadReq struct {
	AgentID string  `json:"agentId"`
	Data    *string `json:"data"`
	Name    string  `json:"name"`
}

// fileUploadValue is dsh FileUploadValue.
type fileUploadValue struct {
	ReceiptID string                       `json:"receiptId"`
	File      attachment.FileAttachmentRef `json:"file"`
}

// fileReceipts is the per-session staged-upload table (dsh stagedFiles).
// A receipt stays resolvable until the prompt that carries it is observed:
// session.prompt binds it to the prompt's requestId (rolled back when the
// prompt is not admitted), and it retires when that prompt's user/message
// reaches history or its queued occurrence is removed (dsh bindPrompt /
// observeSessionEvent / retirePrompt).
type fileReceipts struct {
	mu       sync.Mutex
	sessions map[string]map[string]*stagedUpload
}

type stagedUpload struct {
	file attachment.FileAttachmentRef
	// requestID is the prompt the receipt is bound to; empty while unbound.
	requestID string
}

func (r *fileReceipts) stage(sessionID string, file attachment.FileAttachmentRef) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	id = id[:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions == nil {
		r.sessions = map[string]map[string]*stagedUpload{}
	}
	if r.sessions[sessionID] == nil {
		r.sessions[sessionID] = map[string]*stagedUpload{}
	}
	r.sessions[sessionID][id] = &stagedUpload{file: file}
	return id
}

// Resolve implements attachment.FileReceipts.
func (r *fileReceipts) Resolve(sessionID, receiptID string) (attachment.FileAttachmentRef, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.sessions[sessionID][receiptID]
	if !ok {
		return attachment.FileAttachmentRef{}, false
	}
	return u.file, true
}

// BindPrompt binds receipts to the prompt requestID while it enters the
// inbox (dsh bindPrompt). The returned rollback restores every prior
// binding; call it when the prompt is not admitted.
func (r *fileReceipts) BindPrompt(sessionID string, receiptIDs []string, requestID string) (rollback func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	type prior struct {
		upload    *stagedUpload
		requestID string
	}
	var bound []prior
	for _, id := range receiptIDs {
		if u, ok := r.sessions[sessionID][id]; ok {
			bound = append(bound, prior{u, u.requestID})
			u.requestID = requestID
		}
	}
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, b := range bound {
			b.upload.requestID = b.requestID
		}
	}
}

// RetireRequest drops every receipt bound to requestID (dsh retire): the
// prompt's user/message reached history, or its queued occurrence was
// removed.
func (r *fileReceipts) RetireRequest(sessionID, requestID string) {
	if requestID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	staged := r.sessions[sessionID]
	for id, u := range staged {
		if u.requestID == requestID {
			delete(staged, id)
		}
	}
	if len(staged) == 0 {
		delete(r.sessions, sessionID)
	}
}

// userPromptRequestID returns the browser requestId a user/message event
// carries (source {kind:"user", rpcId}), or "".
func userPromptRequestID(ev session.Event) string {
	if ev.Type != "user/message" {
		return ""
	}
	data, ok := ev.Data.(map[string]any)
	if !ok {
		return ""
	}
	src, _ := data["source"].(map[string]any)
	if kind, _ := src["kind"].(string); kind != "user" {
		return ""
	}
	id, _ := src["rpcId"].(string)
	return id
}

// Retire implements attachment.FileReceipts: drop receipts outright (used
// for a prompt without a requestId, which no later event can name).
func (r *fileReceipts) Retire(sessionID string, receiptIDs []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	staged := r.sessions[sessionID]
	for _, id := range receiptIDs {
		delete(staged, id)
	}
	if len(staged) == 0 {
		delete(r.sessions, sessionID)
	}
}

// uploadFile commits one upload for sessionID (dsh FileUploads.commit).
func (sc *Controller) uploadFile(ctx context.Context, sessionID string, body io.Reader, name string) (fileUploadValue, *gateway.RpcError) {
	if sessionID == "" {
		return fileUploadValue{}, gateway.RpcErr(gateway.CodeBadRequest, "fileUploads.upload: agentId required", nil)
	}
	sess, err := sc.materialize(sessionID)
	if err != nil {
		return fileUploadValue{}, gateway.RpcErr(gateway.CodeSessionNotFound,
			fmt.Sprintf("session %q is not attached", sessionID), map[string]any{"sessionId": sessionID})
	}
	if sess.Header().Origin == "subagent" {
		return fileUploadValue{}, gateway.RpcErr("subagent/attachment-invalid",
			"subagent conversations do not accept file uploads", map[string]any{"reason": "SUBAGENT_FILE_UNSUPPORTED"})
	}
	files := attachment.Files(attachment.Provider(sc.ctx))
	if files == nil {
		return fileUploadValue{}, gateway.RpcErr("gateway/internal", "failed to store file upload: no file-capable attachment store", map[string]any{})
	}
	file, err := files.SaveFile(ctx, body, name)
	if err != nil {
		return fileUploadValue{}, gateway.RpcErr("gateway/internal", "failed to store file upload: "+err.Error(), map[string]any{})
	}
	return fileUploadValue{ReceiptID: sc.uploads.stage(sessionID, file), File: file}, nil
}

// handleFileUpload serves fileUploads.upload (exact base64 bytes).
func (sc *Controller) handleFileUpload(ctx *cordis.Context, req fileUploadReq) (any, *gateway.RpcError) {
	if req.Data == nil {
		return nil, gateway.RpcErr(gateway.CodeBadRequest, "fileUploads.upload: request.data required", nil)
	}
	raw, err := base64.StdEncoding.DecodeString(*req.Data)
	if err != nil || base64.StdEncoding.EncodeToString(raw) != *req.Data {
		return nil, gateway.RpcErr("session/attachment-invalid", "File upload data is not canonical base64.",
			map[string]any{"reason": "INVALID_FILE_BASE64"})
	}
	v, rpcErr := sc.uploadFile(ctx.Std(), req.AgentID, bytes.NewReader(raw), req.Name)
	if rpcErr != nil {
		return nil, rpcErr
	}
	return v, nil
}

// registerFileUploadRoute installs the streaming upload route (dsh
// handleFileUploadHttp).
func (sc *Controller) registerFileUploadRoute() {
	if sc.webserver == nil {
		return
	}
	sc.webserver.RegisterExact(FileUploadPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if rpcErr := sc.gateway.Authorized(r, "session/uploadFileBinary"); rpcErr != nil {
			http.Error(w, rpcErr.Message, http.StatusForbidden)
			return
		}
		mediaType := strings.ToLower(strings.TrimSpace(strings.SplitN(r.Header.Get("Content-Type"), ";", 2)[0]))
		if mediaType != "application/octet-stream" {
			http.Error(w, "content type must be application/octet-stream", http.StatusUnsupportedMediaType)
			return
		}
		q := r.URL.Query()
		sessionID := q.Get("sessionId")
		if sessionID == "" {
			http.Error(w, "sessionId is required", http.StatusBadRequest)
			return
		}
		v, rpcErr := sc.uploadFile(r.Context(), sessionID, r.Body, q.Get("name"))
		var result any
		if rpcErr != nil {
			details := json.RawMessage(rpcErr.Details)
			if len(details) == 0 {
				details = json.RawMessage(`{}`)
			}
			result = map[string]any{"ok": false, "error": map[string]any{"code": rpcErr.Code, "message": rpcErr.Message, "details": details}}
		} else {
			result = map[string]any{"ok": true, "value": v}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(result)
	})
}

// resolvePromptFileReceipts is dsh resolvePromptFileReceipts: resolve each
// file part to its staged upload; the caller binds the returned ids to the
// prompt (fileReceipts.BindPrompt).
func (sc *Controller) resolvePromptFileReceipts(sessionID string, parts []attachment.PromptContentPart) ([]string, *gateway.RpcError) {
	var receipts []string
	for i := range parts {
		if parts[i].Type != "file" {
			continue
		}
		file, ok := sc.uploads.Resolve(sessionID, parts[i].ReceiptID)
		if !ok {
			return nil, gateway.RpcErr("session/attachment-invalid", "File was not uploaded for this session.",
				map[string]any{"reason": "FILE_NOT_STAGED"})
		}
		parts[i].File = &file
		receipts = append(receipts, parts[i].ReceiptID)
	}
	return receipts, nil
}

var _ attachment.FileReceipts = (*fileReceipts)(nil)
