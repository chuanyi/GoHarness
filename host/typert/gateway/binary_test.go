package typertgateway

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"gocordis/cordis"
)

// A BinaryResult goes out as the multipart shape the dsh 0.1.7 client
// parses (client/connection rpc.ts parseBinaryResponse): one `metadata`
// field with the envelope + attachment table, one `bytes-<i>` part each.
func TestBinaryResultMultipartReply(t *testing.T) {
	gw := NewForTest(cordis.New())
	gw.Register("files.read", func(*cordis.Context, json.RawMessage) (any, *RpcError) {
		return BinaryResult{
			Value:       map[string]any{"name": "a.png", "data": nil, "nested": []any{nil}},
			Attachments: []BinaryAttachment{{Path: []any{"data"}, Bytes: []byte{0x89, 'P', 'N', 'G'}}, {Path: []any{"nested", 0}, Bytes: []byte("x")}},
		}, nil
	})
	body, _ := json.Marshal(RpcMessage{Type: MsgClientRequest, RpcID: "r1", Method: "files.read"})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/files.read", bytes.NewReader(body))
	req.Host = "127.0.0.1:3080" // the gateway trust fence admits loopback hosts
	gw.Handler(rec, req)

	mediaType, params, err := mime.ParseMediaType(rec.Header().Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" {
		t.Fatalf("content-type = %q (%v) body=%s", rec.Header().Get("Content-Type"), err, rec.Body.String())
	}
	fields := map[string][]byte{}
	mr := multipart.NewReader(rec.Body, params["boundary"])
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, dup := fields[p.FormName()]; dup {
			t.Fatalf("duplicate field %q", p.FormName())
		}
		fields[p.FormName()], _ = io.ReadAll(p)
	}
	var meta struct {
		Type   string `json:"type"`
		RpcID  string `json:"rpcId"`
		Result struct {
			OK    bool           `json:"ok"`
			Value map[string]any `json:"value"`
		} `json:"result"`
		Attachments []struct {
			Path  []any  `json:"path"`
			Codec string `json:"codec"`
			Part  string `json:"part"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal(fields["metadata"], &meta); err != nil {
		t.Fatalf("metadata: %v (%s)", err, fields["metadata"])
	}
	if meta.Type != MsgServerResponse || meta.RpcID != "r1" || !meta.Result.OK || meta.Result.Value["data"] != nil {
		t.Fatalf("envelope = %+v", meta)
	}
	if len(meta.Attachments) != 2 || meta.Attachments[0].Codec != "bytes" || meta.Attachments[1].Path[1] != float64(0) {
		t.Fatalf("attachments = %+v", meta.Attachments)
	}
	if string(fields[meta.Attachments[0].Part]) != "\x89PNG" || string(fields[meta.Attachments[1].Part]) != "x" {
		t.Fatalf("parts = %q / %q", fields[meta.Attachments[0].Part], fields[meta.Attachments[1].Part])
	}
	if len(fields) != 3 {
		t.Fatalf("fields = %d, want metadata + 2 parts", len(fields))
	}
}
