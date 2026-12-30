package jobs

import "strings"

// RenderModelDelta renders one consuming read for the model (dsh
// tool-jobs renderModelDelta): stdout and unlabeled chunks in order,
// then every stderr chunk in one `[stderr]` section, exactly as the
// shell tools render a foreground result. `log` chunks are observer
// narration and never reach the model. Lost bytes end the read with
// the dropped-output notice naming the job's spill files.
func RenderModelDelta(chunks []JobChunk, lossy bool, spillPaths []string) string {
	var out, errOut strings.Builder
	gap := false
	for _, c := range chunks {
		switch c.Channel {
		case ChannelLog:
			continue
		case ChannelStderr:
			errOut.WriteString(c.Text)
		default:
			out.WriteString(c.Text)
		}
		if c.GapBefore {
			gap = true
		}
	}
	body := out.String()
	if errOut.Len() > 0 {
		if body != "" && !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		body += "[stderr]\n" + errOut.String()
	}
	if !lossy && !gap {
		return body
	}
	where := "(unavailable)"
	if len(spillPaths) > 0 {
		where = strings.Join(spillPaths, ", ")
	}
	if body != "" && !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return body + "[some output was dropped from memory; full output: " + where + "]"
}
