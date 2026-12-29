import { defineExtension } from '../../src/extension';
import { requireModel } from '../../src/model';

/** Controlled fixture with a declared model dependency and no network grant. */
export const modelConsumer = defineExtension((core) => {
  const models = requireModel(core);
  const service = core.service('modelprobe', {
    chat() {
      const snapshot = models.snapshot();
      const target = models.resolve('dialogue');
      const reply = models.chat('dialogue', {
        Messages: [{ Role: 'user', Content: 'probe' }],
      });
      return { revision: snapshot.revision, target: target.UpstreamModel, reply };
    },
    stream() {
      const parts: string[] = [];
      const reply = models.stream('dialogue', {
        Messages: [{ Role: 'user', Content: 'probe' }],
        Tools: [{ Name: 'ts_echo', Parameters: { type: 'object' } }],
      }, (text) => parts.push(text));
      return { parts, reply };
    },
    embed(input) {
      if (typeof input !== 'string') return models.embed(['a', 'b']);
      // Exercise a large model batch but keep the ordinary probe reply small.
      const { Vectors } = models.embed([input, input, input]);
      if (!Array.isArray(Vectors)) throw Error();
      return Vectors.map((v: number[]) => [v.length, v[0], v[v.length - 1]]);
    },
  });
  return () => service();
});
