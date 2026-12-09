package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/strio-dev/bale/internal/localstore"
	"github.com/strio-dev/bale/store"
)

func writeBundleList(out io.Writer, entries []store.Entry, quiet, noTrunc bool) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if !quiet {
		if _, err := fmt.Fprintln(table, "NAMES\tID\tCONTENT"); err != nil {
			return err
		}
	}
	ids := bundleListIDs(entries, noTrunc)
	for i, entry := range entries {
		id := ids[i]
		if quiet {
			if _, err := fmt.Fprintln(table, id); err != nil {
				return err
			}
			continue
		}
		names := strings.Join(entry.Names, ", ")
		if names == "" {
			names = "<none>"
		}
		content := "complete"
		if entry.MetadataOnly {
			content = "metadata"
		}
		if _, err := fmt.Fprintf(table, "%s\t%s\t%s\n", names, id, content); err != nil {
			return err
		}
	}
	return table.Flush()
}

// bundleListIDs chooses selectors from the same listing snapshot. A short ID
// must be unique among roots and must select a root, not an alias (even an
// alias of the same root, because removal distinguishes the two).
func bundleListIDs(entries []store.Entry, noTrunc bool) []string {
	ids := make([]string, len(entries))
	for i, entry := range entries {
		ids[i] = entry.Descriptor.Digest.String()
	}
	if noTrunc {
		return ids
	}
	roots := append([]string(nil), ids...)
	names := make(map[string]bool)
	for _, entry := range entries {
		for _, name := range entry.Names {
			names[name] = true
		}
	}
	sort.Strings(roots)
	lengths := make(map[string]int, len(roots))
	for i, root := range roots {
		length := strings.IndexByte(root, ':') + 1 + 12
		for _, neighbor := range []int{i - 1, i + 1} {
			if neighbor < 0 || neighbor >= len(roots) || roots[neighbor] == root {
				continue
			}
			common := 0
			for common < len(root) && common < len(roots[neighbor]) && root[common] == roots[neighbor][common] {
				common++
			}
			if common >= length {
				length = common + 1
			}
		}
		lengths[root] = length
	}
	for i, entry := range entries {
		root := ids[i]
		for length := lengths[root]; length < len(root); length++ {
			candidate := root[:length]
			if entry.Descriptor.Digest.Algorithm() == "sha256" {
				candidate = strings.TrimPrefix(candidate, "sha256:")
			}
			name, err := localstore.NormalizeTag(candidate)
			if err == nil && names[name] {
				continue
			}
			ids[i] = candidate
			break
		}
	}
	return ids
}
