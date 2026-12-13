// Package digest parses, validates and acknowledges the hive-root DIGEST.md: the
// daily human-facing summary written by the DIGEST honeybee (docs/digest.md).
// Deterministic; no LLM. The DIGEST honeybee authors the prose; beehived only
// ever stamps ack metadata onto existing items.
//
// DIGEST.md format (line-oriented):
//
//	<!-- Beehive-Digest: base=<sha> generated=<RFC3339> -->
//	# Hive digest
//
//	Optional intro markdown.
//
//	## <section, usually a submodule name>
//	Summary markdown for the section.
//
//	- <one-line item text> <!-- digest-item id=<id> refs=<a,b> -->
//	- <one-line item text> <!-- digest-item id=<id> refs=<a,b> ack=<RFC3339> -->
//
// The stamp's base is the hive commit the digest summarizes up to: the next
// digest pass reads only history after it (the ratchet that keeps every pass's
// read bounded). An item is one bullet line carrying a digest-item comment; its
// id is unique within the file. ack=<RFC3339> means the operator saw the item;
// it resolves nothing. The next digest pass drops or rewrites every acked item,
// so acks never accumulate.
package digest

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// File is the hive-root file name.
const File = "DIGEST.md"

var (
	stampRe = regexp.MustCompile(`^<!-- Beehive-Digest: (.*?) -->\s*$`)
	itemRe  = regexp.MustCompile(`^- (.*?)\s*<!-- digest-item (.*?) -->\s*$`)
	idRe    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)
	shaRe   = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

// Item is one acknowledgeable digest entry.
type Item struct {
	ID      string
	Text    string // markdown, without the metadata comment
	Section string // enclosing "## " heading ("" before the first one)
	Refs    []string
	Ack     time.Time // zero when not acknowledged
	line    int
	attrs   []attr
}

// Acked reports whether the operator acknowledged the item.
func (it Item) Acked() bool { return !it.Ack.IsZero() }

type attr struct{ k, v string }

// Section is a "## " heading with its non-item markdown and its items, in file
// order. The pre-heading intro is a Section with an empty Title.
type Section struct {
	Title string
	Body  string
	Items []Item
}

// Digest is a parsed DIGEST.md.
type Digest struct {
	Base      string
	Generated time.Time
	Items     []Item
	lines     []string
}

// Parse reads DIGEST.md content. It is strict about the parts the runner and
// beehived rely on: the Beehive-Digest stamp with a commit-shaped base, and
// well-formed, uniquely identified items. A bullet line that merely mentions
// "digest-item" without matching the item grammar is rejected rather than
// silently treated as prose, so a malformed item can never become
// unacknowledgeable.
func Parse(content string) (*Digest, error) {
	d := &Digest{lines: strings.Split(content, "\n")}
	section := ""
	seen := map[string]bool{}
	stamped := false
	for i, ln := range d.lines {
		if m := stampRe.FindStringSubmatch(ln); m != nil {
			if stamped {
				return nil, fmt.Errorf("digest: line %d: second Beehive-Digest stamp", i+1)
			}
			stamped = true
			for _, a := range parseAttrs(m[1]) {
				switch a.k {
				case "base":
					d.Base = a.v
				case "generated":
					t, err := time.Parse(time.RFC3339, a.v)
					if err != nil {
						return nil, fmt.Errorf("digest: line %d: bad generated=%q: %w", i+1, a.v, err)
					}
					d.Generated = t
				}
			}
			continue
		}
		if strings.HasPrefix(ln, "## ") {
			section = strings.TrimSpace(strings.TrimPrefix(ln, "## "))
			continue
		}
		if !strings.Contains(ln, "digest-item") {
			continue
		}
		m := itemRe.FindStringSubmatch(ln)
		if m == nil {
			return nil, fmt.Errorf("digest: line %d: malformed item (want `- <text> <!-- digest-item id=<id> ... -->` on one line)", i+1)
		}
		it := Item{Text: strings.TrimSpace(m[1]), Section: section, line: i, attrs: parseAttrs(m[2])}
		for _, a := range it.attrs {
			switch a.k {
			case "id":
				it.ID = a.v
			case "refs":
				for _, r := range strings.Split(a.v, ",") {
					if r = strings.TrimSpace(r); r != "" {
						it.Refs = append(it.Refs, r)
					}
				}
			case "ack":
				t, err := time.Parse(time.RFC3339, a.v)
				if err != nil {
					return nil, fmt.Errorf("digest: line %d: bad ack=%q: %w", i+1, a.v, err)
				}
				it.Ack = t
			}
		}
		if !idRe.MatchString(it.ID) {
			return nil, fmt.Errorf("digest: line %d: item id %q is missing or invalid", i+1, it.ID)
		}
		if seen[it.ID] {
			return nil, fmt.Errorf("digest: line %d: duplicate item id %q", i+1, it.ID)
		}
		if it.Text == "" {
			return nil, fmt.Errorf("digest: line %d: item %s has no text", i+1, it.ID)
		}
		seen[it.ID] = true
		d.Items = append(d.Items, it)
	}
	if !stamped {
		return nil, fmt.Errorf("digest: missing `<!-- Beehive-Digest: base=<sha> generated=<RFC3339> -->` stamp")
	}
	if !shaRe.MatchString(d.Base) {
		return nil, fmt.Errorf("digest: stamp base %q is not a commit sha", d.Base)
	}
	return d, nil
}

// parseAttrs splits `k=v k2=v2` (values contain no spaces).
func parseAttrs(s string) []attr {
	var out []attr
	for _, f := range strings.Fields(s) {
		k, v, ok := strings.Cut(f, "=")
		if !ok {
			continue
		}
		out = append(out, attr{k, v})
	}
	return out
}

// Sections groups the digest into its headings for rendering: each section's
// Body is its markdown with the stamp, title and item lines removed.
func (d *Digest) Sections() []Section {
	itemAt := map[int]Item{}
	for _, it := range d.Items {
		itemAt[it.line] = it
	}
	var out []Section
	cur := Section{}
	var body []string
	flush := func() {
		cur.Body = strings.TrimSpace(strings.Join(body, "\n"))
		if cur.Title != "" || cur.Body != "" || len(cur.Items) > 0 {
			out = append(out, cur)
		}
	}
	for i, ln := range d.lines {
		if stampRe.MatchString(ln) || strings.HasPrefix(ln, "# ") {
			continue
		}
		if strings.HasPrefix(ln, "## ") {
			flush()
			cur = Section{Title: strings.TrimSpace(strings.TrimPrefix(ln, "## "))}
			body = nil
			continue
		}
		if it, ok := itemAt[i]; ok {
			cur.Items = append(cur.Items, it)
			continue
		}
		body = append(body, ln)
	}
	flush()
	return out
}

// Pending returns the items not yet acknowledged.
func (d *Digest) Pending() []Item {
	var out []Item
	for _, it := range d.Items {
		if !it.Acked() {
			out = append(out, it)
		}
	}
	return out
}

// UnknownIDError lists requested ids absent from the digest.
type UnknownIDError struct{ IDs []string }

func (e *UnknownIDError) Error() string {
	return "digest: unknown item id(s): " + strings.Join(e.IDs, ", ")
}

// Ack stamps ack=<at> on every listed item not already acknowledged and returns
// how many it stamped. Already-acked items are left untouched (idempotent: a
// repeated or double-submitted ack never rewrites the first timestamp). Any id
// not in the digest fails the whole call before anything is changed, so a stale
// page can never ack a partial set.
func (d *Digest) Ack(ids []string, at time.Time) (int, error) {
	byID := map[string]int{}
	for i, it := range d.Items {
		byID[it.ID] = i
	}
	var unknown []string
	for _, id := range ids {
		if _, ok := byID[id]; !ok {
			unknown = append(unknown, id)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return 0, &UnknownIDError{IDs: unknown}
	}
	stamp := at.UTC().Format(time.RFC3339)
	n := 0
	for _, id := range ids {
		it := &d.Items[byID[id]]
		if it.Acked() {
			continue
		}
		it.Ack = at.UTC().Truncate(time.Second)
		it.attrs = append(it.attrs, attr{"ack", stamp})
		d.lines[it.line] = renderItem(*it)
		n++
	}
	return n, nil
}

func renderItem(it Item) string {
	parts := make([]string, 0, len(it.attrs))
	for _, a := range it.attrs {
		parts = append(parts, a.k+"="+a.v)
	}
	return "- " + it.Text + " <!-- digest-item " + strings.Join(parts, " ") + " -->"
}

// String renders the (possibly acked) digest back to file content.
func (d *Digest) String() string { return strings.Join(d.lines, "\n") }
