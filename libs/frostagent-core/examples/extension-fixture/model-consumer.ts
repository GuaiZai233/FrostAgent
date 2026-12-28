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
    embed() {
      return models.embed(['a', 'b']);
    },
  });
  return () => service();
});
