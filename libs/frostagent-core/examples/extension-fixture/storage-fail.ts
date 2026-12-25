import { defineExtension } from '../../src/extension';

/** Controlled fixture whose activation-time migration intentionally fails. */
export const storageFail = defineExtension((core) => {
  core.storage.declare({
    storageVersion: 2,
    tables: [
      {
        table: 'stickers',
        fields: {
          id: 'unsigned',
          name: { type: 'string', unique: true },
          usageCount: 'unsigned',
          tag: { type: 'string', nullable: true },
        },
        options: { primary: 'id', autoInc: true },
      },
    ],
    migrations: [
      {
        version: 2,
        steps: [
          { op: 'dropField', table: 'stickers', field: 'doesNotExist' },
        ],
      },
    ],
  });
  const tool = core.tool({
    name: 'fixture_storage_fail',
    description: 'Should never be published when activation migration fails.',
    parameters: {
      type: 'object',
      properties: {},
      additionalProperties: false,
    },
    run() {
      return 'unreachable';
    },
  });
  return () => {
    tool();
  };
});
