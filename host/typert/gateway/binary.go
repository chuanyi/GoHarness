package typertgateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/textproto"
)

// BinaryAttachment is one byte payload of a unary result, placed at a path
// through the JSON value (dsh ConnectionRpcAttachment). The value holds
// null at that path.
type BinaryAttachment struct {
	Path  []any // string keys and int indexes, from the result root
	Bytes []byte
}

// BinaryResult is a unary handler result carrying raw bytes (dsh 0.1.7
// "binary fields in Remote results"): Value is the JSON metadata with null
// placeholders, Attachments the bytes. A result without attachments is
// sent as ordinary JSON.
type BinaryResult struct {
	Value       any
	Attachments []BinaryAttachment
}

// writeBinaryReply sends a successful result with byte attachments as
// multipart/form-data (dsh client/connection rpc-host fullResponse): a
// `metadata` field holding the server-response envelope plus an
// `attachments` table [{path, codec: "bytes", part}], and one `bytes-<i>`
// file part per attachment. The client restores each part at its path.
func writeBinaryReply(w http.ResponseWriter, rpcID string, br BinaryResult) error {
	value, err := json.Marshal(br.Value)
	if err != nil {
		return fmt.Errorf("gateway: encode binary result: %w", err)
	}
	table := make([]map[string]any, 0, len(br.Attachments))
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for i, a := range br.Attachments {
		part := fmt.Sprintf("bytes-%d", i)
		table = append(table, map[string]any{"path": a.Path, "codec": "bytes", "part": part})
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename="blob"`, part))
		h.Set("Content-Type", "application/octet-stream")
		pw, err := mw.CreatePart(h)
		if err != nil {
			return err
		}
		if _, err := pw.Write(a.Bytes); err != nil {
			return err
		}
	}
	metadata, err := json.Marshal(map[string]any{
		"type":        MsgServerResponse,
		"rpcId":       rpcID,
		"result":      map[string]any{"ok": true, "value": json.RawMessage(value)},
		"attachments": table,
	})
	if err != nil {
		return err
	}
	if err := mw.WriteField("metadata", string(metadata)); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}
	w.Header().Set("Content-Type", mw.FormDataContentType())
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(body.Bytes())
	return err
}
