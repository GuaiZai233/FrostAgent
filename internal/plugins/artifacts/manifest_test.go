package artifacts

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

func TestFrozenDispatchPins(t *testing.T) {
	for _, tc := range []struct {
		id, digest string
		profile    legacyDispatch
	}{
		{Bundled, "4f269c4079f26f649f8b351508ea35859c6b865f28721a0afd8f5f1f6362b37b", legacyEcho},
		{Local, "cc86c97ee0fb6cf9aba8e7cad61b10cb1ad77188fa3663fcc9ea25aad5d97495", legacyEcho},
		{Local, "67be138871679d3eb9b14cc843a1e757988ce25aad05c8e5952b9df51936631f", legacyCount},
		{Sticker, "06c5c4c11639085d6b6eabc5677581f796cdb972d662c3737188a5c0484bc81a", legacySticker},
		{Sticker, "92ea36d4ac71518cf69cb0a37df0b2bfc964e77bb13c577fa599a7456588321a", legacySticker},
	} {
		if got, ok := dispatchProfile(tc.id, tc.digest, nil); !ok || got != tc.profile {
			t.Fatalf("wrong profile for %s: %v, %v", tc.digest, got, ok)
		}
		// Even a current pin in the wrong channel cannot override a frozen channel.
		pins := map[string]string{"bundled.json": tc.digest, "local.json": tc.digest, "sticker.json": tc.digest}
		for _, id := range []string{"", "unknown", Bundled, Local, Sticker} {
			if _, ok := dispatchProfile(id, tc.digest, pins); ok != (id == tc.id) {
				t.Fatalf("wrong trust decision for %s on channel %q", tc.digest, id)
			}
		}
		if _, ok := dispatchProfile(tc.id, tc.digest[:63], nil); ok {
			t.Fatalf("accepted a nonexact match for %s", tc.digest)
		}
	}
}

const sample = `{"metadata":{"name":"localdemo","version":"1.0.0","api_version":"^1.0.0","main":"main.js"},"permissions":["demo.echo"],"main.js":"fixture"}`

func pin(data string) map[string]string {
	return map[string]string{"local.json": fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
}

func TestVerifiedPermissionsRequireExactDeclaration(t *testing.T) {
	raw := strings.Replace(sample, `"demo.echo"`, `"demo.echo","demo.count"`, 1)
	v, err := verify(Local, raw, "unknown", pin(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !v.MatchesPermissions([]string{Echo, Count}) {
		t.Fatal("rejected exact declaration")
	}
	for _, grants := range [][]string{nil, {Echo}, {Count, Echo}, {Echo, Echo}, {Echo, Count, Count}} {
		if v.MatchesPermissions(grants) {
			t.Errorf("matched different grants: %v", grants)
		}
	}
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
