package plugins

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestCompatibility(t *testing.T) {
	for _, c := range []struct {
		version, expr string
		want          bool
	}{
		{"1.0.0", "^1.0.0", true}, {"1.9.0+test", "^1.0.0", true}, {"2.0.0", "^1.0.0", false},
		{"1.0.0", "^1.0.1", false}, {"0.1.9", "^0.1.0", true}, {"0.2.0", "^0.1.0", false}, {"0.0.2", "^0.0.1", false},
		{"1.0.0", ">=1.0.0 <2.0.0", true}, {"2.0.0", ">=1.0.0 <2.0.0", false}, {"1.0.1", ">1.0.0 <=1.0.1", true},
		{"1.2.3-rc.1", "1.2.3-rc.1", true}, {"1.2.3-rc.1", "^1.0.0", false}, {"1.0.0", "^1.0.0-rc.1", false},
		{"unknown", ">=0.0.0", false}, {"1ae5abc", ">0.0.0", false}, {"1.0", "1.0.0", false}, {"1.0.0", "", false},
		{"1.0.0", "1.0", false}, {"1.0.0", "^01.0.0", false}, {"1.0.0", ">=1.0.0 || <2.0.0", false},
	} {
		if matches(c.version, c.expr) != c.want {
			t.Errorf("%q vs %q want %v", c.version, c.expr, c.want)
		}
	}
}

const sample = `{"metadata":{"name":"localdemo","version":"1.0.0","api_version":"^1.0.0","main":"main.js"},"permissions":["demo.echo"],"main.js":"fixture"}`

func pin(data string) map[string]string {
	return map[string]string{"local.json": fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
}
func TestManifestAndSource(t *testing.T) {
	pins := pin(sample)
	v, err := verify(Local, sample, "unknown", pins)
	if err != nil || v.ID() != Local || v.Script() != "fixture" || !v.NewerThan("0.9.0") || v.NewerThan("1.0.0") {
		t.Fatal(v, err)
	}
	v.Permissions()[0] = "other"
	if v.Permissions()[0] != Echo {
		t.Fatal("mutable permissions")
	}
	if _, err := verify(Bundled, sample, "unknown", pins); err == nil {
		t.Fatal("wrong source")
	}
	for _, raw := range []string{sample + " ", strings.Replace(sample, "fixture", "changed", 1), strings.Replace(sample, "1.0.0", "1.0.1", 1)} {
		if _, err := verify(Local, raw, "unknown", pins); err == nil {
			t.Fatal("accepted modified bytes")
		}
	}
	for _, change := range [][2]string{{"localdemo", "other"}, {"main.js", "../main.js"}, {"fixture", ""}, {"1.0.0", "1"}, {`"demo.echo"`, `"demo.echo","demo.echo"`}, {`"demo.echo"`, `"demo.echo","process.exec"`}, {`"name"`, `"Name"`}, {`"name"`, `"name":"other","name"`}, {`"metadata"`, `"extra":true,"metadata"`}, {`"metadata"`, `"metadata":null,"metadata"`}} {
		raw := strings.Replace(sample, change[0], change[1], 1)
		if _, err := verify(Local, raw, "1.0.0", pin(raw)); !errors.Is(err, ErrArtifact) {
			t.Errorf("accepted %q: %v", raw, err)
		}
	}
	raw := strings.Replace(sample, `"main"`, `"frostagent_version":">=1.0.0 <2.0.0","main"`, 1)
	for _, host := range []string{"unknown", "0000000", "2.0.0"} {
		if _, err := verify(Local, raw, host, pin(raw)); !errors.Is(err, ErrVersion) {
			t.Error(host, err)
		}
	}
	if _, err := verify(Local, raw, "1.2.0", pin(raw)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`null`, `""`, `true`, `[]`} {
		malformed := strings.Replace(sample, `"main"`, `"frostagent_version":`+bad+`,"main"`, 1)
		if _, err := verify(Local, malformed, "unknown", pin(malformed)); !errors.Is(err, ErrVersion) {
			t.Fatal(bad, err)
		}
	}
	raw = strings.Replace(sample, "^1.0.0", "^2.0.0", 1)
	if _, err := verify(Local, raw, "1.0.0", pin(raw)); !errors.Is(err, ErrVersion) {
		t.Fatal(err)
	}
}
