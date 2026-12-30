package workspacechanges

import (
	"fmt"
	"strconv"
	"strings"
)

// numstatEntry is one `git diff-tree --numstat` record; paths are
// slash-separated and relative to the repository root.
type numstatEntry struct {
	status      string
	sameContent bool
	path        string
	oldPath     string // before a detected rename; "" when the path was kept
	added       int
	deleted     int
	binary      bool
}

// parseNumstat parses NUL-terminated numstat records (dsh parseNumstat). A
// rename record carries an empty path followed by the old and new paths.
func parseNumstat(output string) ([]numstatEntry, error) {
	queue := strings.Split(output, "\x00")
	if queue[len(queue)-1] != "" {
		return nil, fmt.Errorf("numstat output is not NUL-terminated")
	}
	queue = queue[:len(queue)-1]
	// Git emits all raw records before numstat. Join by both paths because
	// numstat can omit unchanged statistics. Never infer status from counts.
	type pair struct{ old, path string }
	type metadata struct {
		status string
		same   bool
	}
	raw := map[pair]metadata{}
	for len(queue) > 0 && strings.HasPrefix(queue[0], ":") {
		fields := strings.Fields(queue[0])
		if len(fields) != 5 || len(queue) < 2 {
			return nil, fmt.Errorf("malformed raw diff")
		}
		key := pair{path: queue[1]}
		queue = queue[2:]
		status := ""
		switch fields[4][0] {
		case 'A':
			status = "added"
		case 'D':
			status = "deleted"
		case 'M', 'T':
			status = "modified"
		case 'R', 'C':
			if len(queue) == 0 {
				return nil, fmt.Errorf("missing raw target")
			}
			key = pair{key.path, queue[0]}
			queue = queue[1:]
			if fields[4][0] == 'R' {
				status = "renamed"
			}
		}
		raw[key] = metadata{status, fields[2] == fields[3]}
	}
	var entries []numstatEntry
	for len(queue) > 0 {
		record := queue[0]
		queue = queue[1:]
		// Only the first two tabs separate fields; a file name keeps its own tabs.
		first := strings.IndexByte(record, '\t')
		second := -1
		if first >= 0 {
			if i := strings.IndexByte(record[first+1:], '\t'); i >= 0 {
				second = first + 1 + i
			}
		}
		if second < 0 {
			return nil, fmt.Errorf("malformed numstat record: %s", record)
		}
		added, deleted, target := record[:first], record[first+1:second], record[second+1:]
		oldPath := ""
		if target == "" {
			if len(queue) < 2 {
				return nil, fmt.Errorf("malformed numstat rename record")
			}
			oldPath, target = queue[0], queue[1]
			queue = queue[2:]
		}
		m, ok := raw[pair{oldPath, target}]
		if !ok && oldPath != "" {
			m.status = "renamed"
		}
		e := numstatEntry{status: m.status, sameContent: m.status == "renamed" && m.same, path: target, oldPath: oldPath, binary: added == "-"}
		if !e.binary {
			e.added, _ = strconv.Atoi(added)
			e.deleted, _ = strconv.Atoi(deleted)
		}
		entries = append(entries, e)
	}
	return entries, nil
}
