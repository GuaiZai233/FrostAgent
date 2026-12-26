import { defineExtension } from '../../src/extension';
import type { StorageOperation } from '../../src/storage';

function record(value: unknown): Record<string, unknown> {
  if (value === null || typeof value !== 'object' || Array.isArray(value))
    throw Error();
  return value as Record<string, unknown>;
}

function tableName(value: unknown): string {
  if (typeof value !== 'string' || !value) throw Error();
  return value;
}

function tableValues(value: unknown): Record<string, unknown> {
  return record(value);
}

/** Controlled storage fixture: activation declaration plus routine db/kv calls. */
export const storage = defineExtension((core) => {
  core.storage.declare({
    storageVersion: 1,
    tables: [
      {
        table: 'stickers',
        fields: {
          id: 'unsigned',
          name: { type: 'string', unique: true },
          usageCount: { type: 'unsigned', default: 0 },
          tag: { type: 'string', nullable: true },
        },
        options: { primary: 'id', autoInc: true },
      },
    ],
  });
  const db = core.storage.db;
  const kv = core.storage.kv;

  const tool = core.tool({
    name: 'fixture_storage',
    description: 'Run one declarative plugin storage operation.',
    parameters: {
      type: 'object',
      properties: {
        op: { type: 'string' },
        table: { type: 'string' },
        fields: { type: 'object' },
        options: { type: 'object' },
        values: { type: 'object' },
        where: {},
        query: { type: 'object' },
        operations: { type: 'array' },
        key: { type: 'string' },
        value: {},
      },
      required: ['op'],
      additionalProperties: false,
    },
    run({ args }) {
      const input = record(JSON.parse(args));
      const op = input.op;
      if (typeof op !== 'string') throw Error();
      switch (op) {
        case 'define':
          return JSON.stringify(
            db.define(
              tableName(input.table),
              tableValues(input.fields) as Record<string, never>,
              (input.options ?? {}) as never,
            ),
          );
        case 'create':
          return JSON.stringify(
            db.create(tableName(input.table), tableValues(input.values)),
          );
        case 'select':
          return JSON.stringify(
            db.select(tableName(input.table), record(input.query ?? {})),
          );
        case 'update':
          return JSON.stringify(
            db.update(
              tableName(input.table),
              input.where,
              tableValues(input.values),
            ),
          );
        case 'remove':
          return JSON.stringify(db.remove(tableName(input.table), input.where));
        case 'aggregate':
          return JSON.stringify(
            db.aggregate(
              tableName(input.table),
              record(input.query ?? {}) as never,
            ),
          );
        case 'batch':
          return JSON.stringify(
            db.batch((input.operations ?? []) as StorageOperation[]),
          );
        case 'transaction':
          return JSON.stringify(
            db.transaction((input.operations ?? []) as StorageOperation[]),
          );
        case 'kv_set':
          if (typeof input.key !== 'string') throw Error();
          return JSON.stringify(kv.set(input.key, input.value));
        case 'kv_get':
          if (typeof input.key !== 'string') throw Error();
          return JSON.stringify(kv.get(input.key));
        case 'kv_delete':
          if (typeof input.key !== 'string') throw Error();
          return JSON.stringify(kv.delete(input.key));
        default:
          throw Error();
      }
    },
  });

  return () => {
    tool();
  };
});
