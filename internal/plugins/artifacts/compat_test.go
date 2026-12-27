//go:build plugins

package artifacts

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/MoeForge/moejs"
)

func TestVerifiedDispatchScript(t *testing.T) {
	v, err := verify(Local, sample, "unknown", pin(sample))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.DispatchScript(); got != v.Script()+"\nP7.dispatch;" || (Verified{}).DispatchScript() != "" {
		t.Fatalf("unexpected dispatch script: %q", got)
	}
}

type compatReply struct {
	Version   int    `json:"protocolVersion"`
	RequestID string `json:"requestId"`
	OK        bool   `json:"ok"`
	Data      string `json:"data"`
	Error     struct {
		Code string `json:"code"`
	} `json:"error"`
}

func runCompat(t *testing.T, pkg Verified, send func(string) string) func(string, string) compatReply {
	t.Helper()
	program, err := moejs.CompileScriptWith("compat.js", pkg.DispatchScript(), moejs.CompileOptions{Context: t.Context()})
	if err != nil {
		t.Fatal(err)
	}
	rt := moejs.NewRuntime(moejs.Options{DisableDynamicCode: true})
	dispatch, err := rt.RunScript(program)
	if err != nil {
		t.Fatal(err)
	}
	bridge := rt.Function("bridge", 1, func(_ *moejs.Realm, _ moejs.Value, args []moejs.Value) (moejs.Value, error) {
		return moejs.String(send(args[0].String())), nil
	})
	return func(method, payload string) compatReply {
		t.Helper()
		wire := compatJSON(t, map[string]any{"protocolVersion": 1, "requestId": "test", "method": method, "payload": payload})
		p, err := rt.CallFunction(dispatch, moejs.Undefined(), moejs.String(wire), bridge)
		if err != nil {
			t.Fatal(err)
		}
		state, result, ok := moejs.PromiseResult(p)
		var reply compatReply
		if !ok || state != moejs.PromiseFulfilled || json.Unmarshal([]byte(result.String()), &reply) != nil || reply.Version != 1 || reply.RequestID != "test" {
			t.Fatalf("invalid reply: %v", result)
		}
		return reply
	}
}

func compatJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestLegacyDemoDispatch(t *testing.T) {
	const script = `var P7 = {dispatch: async (wire, send) => {
  const {protocolVersion, requestId, method, payload} = JSON.parse(wire);
  const data = method === 'start' ? 'echo' : method === 'stop' ? 'disposed' : send(payload);
  return JSON.stringify({protocolVersion, requestId, ok: true, data});
}};`
	for _, tc := range []struct {
		profile legacyDispatch
		limit   int
	}{{legacyEcho, 4096}, {legacyCount, 4078}} {
		calls := 0
		run := runCompat(t, Verified{script: script, legacy: tc.profile}, func(input string) string {
			calls++
			return input
		})
		var start struct {
			Tools []struct {
				Name       string `json:"name"`
				Parameters struct {
					Properties struct {
						Text struct {
							MaxLength int `json:"maxLength"`
						} `json:"text"`
					} `json:"properties"`
				} `json:"parameters"`
			} `json:"tools"`
			Subscriptions []string `json:"subscriptions"`
		}
		reply := run("start", "")
		if !reply.OK || json.Unmarshal([]byte(reply.Data), &start) != nil || len(start.Tools) != 1 || start.Tools[0].Name != "echo" || start.Tools[0].Parameters.Properties.Text.MaxLength != tc.limit || start.Subscriptions == nil || len(start.Subscriptions) != 0 {
			t.Fatalf("bad demo declaration: %+v", reply)
		}
		invoke := func(name, args string) compatReply {
			return run("invoke", compatJSON(t, map[string]string{"name": name, "args": args}))
		}
		valid := strings.Repeat("a", tc.limit-6) + "🐈\"\n"
		if reply := invoke("echo", compatJSON(t, map[string]string{"text": valid})); !reply.OK || reply.Data != valid {
			t.Fatalf("valid %d-byte invocation rejected: %+v", tc.limit, reply.Error)
		}
		for _, args := range []string{`null`, `[]`, `{}`, `{"text":null}`, `{"text":"ok","extra":1}`, `{"text":"x","\u0074ext":"y"}`, compatJSON(t, map[string]string{"text": valid + "é"})} {
			if reply := invoke("echo", args); reply.OK || reply.Error.Code != "runtime_failed" {
				t.Fatalf("invalid invocation accepted: %+v", reply)
			}
		}
		if reply := invoke("count", `{"text":"x"}`); reply.OK || calls != 1 {
			t.Fatalf("bad input reached the old bridge: %d calls, %+v", calls, reply)
		}
		if reply := run("stop", ""); !reply.OK || reply.Data != "disposed" {
			t.Fatalf("stop did not pass through: %+v", reply)
		}
	}
}

func TestLegacyStickerDispatch(t *testing.T) {
	const tool = `{"name":"send_sticker","description":"old","parameters":{"type":"object"}}`
	run := runCompat(t, Verified{legacy: legacySticker, script: `var P8 = {dispatch: async (wire) => {
  const {protocolVersion, requestId, method, payload} = JSON.parse(wire);
  const data = method === 'start'
    ? '{"tools":[` + tool + `],"guidance":"unchanged","resumeSummaries":true}'
    : method + ':' + payload;
  return JSON.stringify({protocolVersion, requestId, ok: true, data});
}};`}, nil)
	if reply := run("start", ""); !reply.OK || reply.Data != `{"tools":[`+tool+`],"subscriptions":["policy","observe","collected"],"metadata":{"guidance":"unchanged","resumeSummaries":true}}` {
		t.Fatalf("bad sticker declaration: %+v", reply)
	}
	for _, name := range []string{"policy", "observe", "collected"} {
		if reply := run("subscribe", `{"name":"`+name+`","event":{"message_id":"007"}}`); !reply.OK || reply.Data != name+`:{"message_id":"007"}` {
			t.Fatalf("bad event routing: %+v", reply)
		}
	}
	for _, malformed := range []string{`{"name":"invoke","event":{}}`, `{"name":"policy","event":[]}`, `{"name":"observe","event":null}`} {
		if reply := run("subscribe", malformed); reply.OK {
			t.Fatalf("accepted malformed event %s", malformed)
		}
	}
	for _, method := range []string{"invoke", "stop"} {
		if reply := run(method, ` {"x":1}`); !reply.OK || reply.Data != method+`: {"x":1}` {
			t.Fatalf("changed original %s payload: %+v", method, reply)
		}
	}
}
