package digest

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const sample = `<!-- Beehive-Digest: base=0123456789abcdef0123456789abcdef01234567 generated=2026-12-12T06:00:00Z -->
# Hive digest

Quiet day overall.

## flux
Gostream IPv6 planned; Grafana datasource fixed.

- Grafana Beehive datasource repointed to the current LAN IP. <!-- digest-item id=flux:grafana-ip refs=744063a -->
- gostream IPv6 tasks planned. <!-- digest-item id=flux:gostream-ipv6 refs=32027cad ack=2026-12-12T07:00:00Z -->

## pillar
- NEEDS-HUMAN: seed key rotation. <!-- digest-item id=pillar:key-rotation refs=pillar:rotate-seed -->
`

func TestParse(t *testing.T) {
	d, err := Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	if d.Base != "0123456789abcdef0123456789abcdef01234567" || d.Generated.IsZero() {
		t.Fatalf("stamp: %+v", d)
	}
	if len(d.Items) != 3 {
		t.Fatalf("items: %d", len(d.Items))
	}
	it := d.Items[1]
	if it.ID != "flux:gostream-ipv6" || it.Section != "flux" || !it.Acked() || len(it.Refs) != 1 {
		t.Fatalf("item: %+v", it)
	}
	if len(d.Pending()) != 2 {
		t.Fatalf("pending: %d", len(d.Pending()))
	}
	secs := d.Sections()
	if len(secs) != 3 || secs[0].Title != "" || secs[0].Body != "Quiet day overall." ||
		secs[1].Title != "flux" || len(secs[1].Items) != 2 || !strings.HasPrefix(secs[1].Body, "Gostream") {
		t.Fatalf("sections: %+v", secs)
	}
}

func TestParseRejects(t *testing.T) {
	stamp := "<!-- Beehive-Digest: base=abcdef1 -->\n"
	for name, in := range map[string]string{
		"no stamp":   "# Hive digest\n",
		"bad base":   "<!-- Beehive-Digest: base=HEAD -->\n",
		"two stamps": stamp + stamp,
		"malformed":  stamp + "- text <!-- digest-item id=a\n",
		"no id":      stamp + "- text <!-- digest-item refs=x -->\n",
		"bad id":     stamp + "- text <!-- digest-item id=-x -->\n",
		"dup id":     stamp + "- a <!-- digest-item id=x -->\n- b <!-- digest-item id=x -->\n",
		"bad ack":    stamp + "- a <!-- digest-item id=x ack=yesterday -->\n",
	} {
		if _, err := Parse(in); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestAck(t *testing.T) {
	d, err := Parse(sample)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 12, 8, 0, 0, 0, time.UTC)
	n, err := d.Ack([]string{"flux:grafana-ip", "flux:gostream-ipv6", "pillar:key-rotation"}, at)
	if err != nil || n != 2 {
		t.Fatalf("ack: n=%d err=%v", n, err)
	}
	out := d.String()
	if !strings.Contains(out, "id=flux:grafana-ip refs=744063a ack=2026-12-12T08:00:00Z -->") {
		t.Fatalf("ack not stamped:\n%s", out)
	}
	if !strings.Contains(out, "ack=2026-12-12T07:00:00Z") || strings.Count(out, "ack=") != 3 {
		t.Fatalf("existing ack rewritten:\n%s", out)
	}
	// Round-trips and stays idempotent.
	d2, err := Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := d2.Ack([]string{"flux:grafana-ip"}, at.Add(time.Hour)); err != nil || n != 0 || d2.String() != out {
		t.Fatalf("re-ack changed file: n=%d err=%v", n, err)
	}
	if len(d2.Pending()) != 0 {
		t.Fatal("pending after full ack")
	}
	// Only the item lines changed.
	if strings.Count(out, "\n") != strings.Count(sample, "\n") {
		t.Fatal("line count changed")
	}
}

func TestAckUnknownIsAtomic(t *testing.T) {
	d, _ := Parse(sample)
	before := d.String()
	_, err := d.Ack([]string{"flux:grafana-ip", "nope"}, time.Now())
	var ue *UnknownIDError
	if !errors.As(err, &ue) || len(ue.IDs) != 1 || ue.IDs[0] != "nope" {
		t.Fatalf("err: %v", err)
	}
	if d.String() != before {
		t.Fatal("partial ack applied")
	}
}
