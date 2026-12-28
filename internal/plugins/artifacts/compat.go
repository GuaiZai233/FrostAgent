//go:build plugins

package artifacts

// DispatchScript returns a complete executable script that evaluates to the
// wire dispatch function. The authenticated artifact itself remains unchanged.
func (v Verified) DispatchScript() string {
	if v.script == "" {
		return ""
	}
	switch v.legacy {
	case legacyEcho:
		return v.script + oldWireAdapter + "(P7.dispatch, 4096);"
	case legacyCount:
		return v.script + oldWireAdapter + "(P7.dispatch, 4078);"
	case legacySticker:
		return v.script + oldWireAdapter + "(P8.dispatch, 0);"
	default:
		return v.script + "\nP7.dispatch;"
	}
}

// This adapter runs in the same VM and passes through the original, per-call
// Bridge; it grants no capabilities. Only script and fixed literals from the
// verified profile above are used as code. All wire values stay JSON data.
const oldWireAdapter = `
;((dispatch, limit) => {
  const events = ['policy', 'observe', 'collected'];
  const object = (v) => v !== null && typeof v === 'object' && !Array.isArray(v);
  // Require exactly one JSON member; JSON.parse alone drops duplicate keys.
  const oneStringMember = /^\s*\{\s*"(?:[^"\\]|\\.)*"\s*:\s*"(?:[^"\\]|\\.)*"\s*\}\s*$/;
  function fits(text) {
    let bytes = 0;
    for (let i = 0; i < text.length; i++) {
      const cp = text.codePointAt(i);
      bytes += cp < 0x80 ? 1 : cp < 0x800 ? 2 : cp < 0x10000 ? 3 : 4;
      if (bytes > limit) return false;
      if (cp >= 0x10000) i++;
    }
    return true;
  }
  return async (wire, send) => {
    let requestId = '';
    try {
      const request = JSON.parse(wire);
      if (!object(request) || typeof request.requestId !== 'string' || !request.requestId) throw Error();
      requestId = request.requestId;
      const {protocolVersion, method, payload} = request;
      if (protocolVersion !== 1 || typeof payload !== 'string') throw Error();
      switch (method) {
        case 'start':
        case 'stop':
          break;
        case 'invoke':
          if (!limit) break;
          const input = JSON.parse(payload);
          if (!object(input) || input.name !== 'echo' || typeof input.args !== 'string' || !oneStringMember.test(input.args)) throw Error();
          const args = JSON.parse(input.args);
          if (typeof args.text !== 'string' || !fits(args.text)) throw Error();
          request.payload = args.text;
          break;
        case 'subscribe':
          if (limit) throw Error();
          const sub = JSON.parse(payload);
          if (!object(sub) || !events.includes(sub.name) || !object(sub.event)) throw Error();
          request.method = sub.name;
          request.payload = JSON.stringify(sub.event);
          break;
        default:
          throw Error();
      }
      const result = await dispatch(JSON.stringify(request), send);
      if (method !== 'start') return result;
      const reply = JSON.parse(result);
      if (reply.ok !== true) return result;
      if (reply.protocolVersion !== 1 || reply.requestId !== requestId || typeof reply.data !== 'string') throw Error();
      if (limit) {
        if (reply.data !== 'echo') throw Error();
        const description = limit === 4078
          ? "Increment this instance's demo counter and return the supplied text (up to 4078 UTF-8 bytes) with the new count."
          : 'Return the supplied text as data (up to 4096 UTF-8 bytes).';
        const parameters = {
          type: 'object', properties: {text: {type: 'string', maxLength: limit}},
          required: ['text'], additionalProperties: false,
        };
        reply.data = JSON.stringify({tools: [{name: 'echo', description, parameters}], subscriptions: []});
      } else {
        const declaration = JSON.parse(reply.data);
        if (!object(declaration)) throw Error();
        const {tools, guidance, resumeSummaries} = declaration;
        if (!Array.isArray(tools) || typeof guidance !== 'string' || !guidance || typeof resumeSummaries !== 'boolean') throw Error();
        reply.data = JSON.stringify({tools, subscriptions: events, metadata: {guidance, resumeSummaries}});
      }
      return JSON.stringify(reply);
    } catch {
      return JSON.stringify({
        protocolVersion: 1, requestId, ok: false,
        error: {code: 'runtime_failed', message: 'Runtime failed', retryable: false},
      });
    }
  };
})`
