/**
 * Controlled declarative storage SDK. It speaks only the public `storage`
 * service operations over the host bridge; it has no raw SQL and never sees the
 * database connection. Owner identity is supplied by the Host.
 */

export interface StorageCall {
  call(operation: string, input?: unknown): unknown;
}

export type StorageFieldType =
  | 'string'
  | 'text'
  | 'integer'
  | 'unsigned'
  | 'float'
  | 'boolean'
  | 'json'
  | 'datetime';

export interface StorageFieldSpec {
  type: StorageFieldType;
  nullable?: boolean;
  default?: unknown;
  legacy?: string[];
  unique?: boolean;
  index?: boolean;
}

export type StorageField =
  | StorageFieldType
  | StorageFieldSpec
  | [StorageFieldType | StorageFieldSpec, ...string[]];

export interface StorageIndex {
  name?: string;
  fields: string[];
  unique?: boolean;
}

export interface StorageMigrationStep {
  op:
    | 'dropTable'
    | 'dropField'
    | 'addField'
    | 'renameField'
    | 'changeType'
    | 'alterField'
    | 'setPrimary'
    | 'transform'
    | 'createTable'
    | 'splitTable'
    | 'mergeTable';
  table?: string;
  target?: string;
  field?: string;
  from?: string;
  to?: string;
  fields?: Record<string, StorageField>;
  mapping?: Record<string, string>;
  options?: StorageDefineOptions;
  type?: StorageFieldType;
  action?: string;
  value?: unknown;
  source?: string;
  sources?: string[];
  where?: unknown;
  autoInc?: boolean;
}

export interface StorageMigration {
  version: number;
  steps: StorageMigrationStep[];
}

export interface StorageDefineOptions {
  primary?: string;
  autoInc?: boolean;
  indexes?: StorageIndex[];
}

export interface StorageTableDeclaration {
  table: string;
  fields: Record<string, StorageField>;
  options?: StorageDefineOptions;
}

export interface StorageDeclaration {
  storageVersion?: number;
  tables: StorageTableDeclaration[];
  migrations?: StorageMigration[];
}

export interface StorageSelectQuery {
  fields?: string[];
  where?: unknown;
  order?: string | Array<{ field: string; desc?: boolean; dir?: string }>;
  limit?: number;
  offset?: number;
}

export interface StorageAggregateItem {
  op: 'count' | 'sum' | 'avg' | 'min' | 'max';
  field?: string;
  as?: string;
}

export interface StorageAggregateQuery {
  where?: unknown;
  aggregate: StorageAggregateItem[];
  groupBy?: string[];
  order?: StorageSelectQuery['order'];
  limit?: number;
  offset?: number;
}

export interface StorageOperation {
  op: 'create' | 'select' | 'update' | 'remove' | 'aggregate' | 'kv_set' | 'kv_delete';
  table?: string;
  values?: Record<string, unknown>;
  where?: unknown;
  fields?: string[];
  order?: StorageSelectQuery['order'];
  limit?: number;
  offset?: number;
  aggregate?: StorageAggregateItem[];
  groupBy?: string[];
  key?: string;
  value?: unknown;
}

export interface StorageKV {
  set(key: string, value: unknown): boolean;
  get(key: string): unknown;
  delete(key: string): number;
}

export interface StorageDB {
  define(
    table: string,
    fields: Record<string, StorageField>,
    options?: StorageDefineOptions,
  ): { table: string; storageVersion: number };
  create(
    table: string,
    values: Record<string, unknown>,
  ): Record<string, unknown>;
  select(
    table: string,
    query?: StorageSelectQuery,
  ): Array<Record<string, unknown>>;
  update(
    table: string,
    where: unknown,
    values: Record<string, unknown>,
  ): number;
  remove(table: string, where?: unknown): number;
  aggregate(table: string, query: StorageAggregateQuery): unknown;
  batch(operations: StorageOperation[]): unknown[];
  transaction(operations: StorageOperation[]): unknown[];
}

export interface StorageApi {
  /** Record the plugin-level declaration during activation only. */
  declare(declaration: StorageDeclaration): void;
  readonly db: StorageDB;
  readonly kv: StorageKV;
}

export function createStorage(
  service: StorageCall,
  recordDeclaration?: (declaration: StorageDeclaration) => void,
): StorageApi {
  const call = (operation: string, input: unknown): unknown =>
    service.call(operation, input);

  const db: StorageDB = {
    define(table, fields, options = {}) {
      return call('define', {
        table,
        fields,
        options,
      }) as { table: string; storageVersion: number };
    },
    create(table, values) {
      return call('create', { table, values }) as Record<string, unknown>;
    },
    select(table, query = {}) {
      return call('select', { table, ...query }) as Array<
        Record<string, unknown>
      >;
    },
    update(table, where, values) {
      return call('update', { table, where, values }) as number;
    },
    remove(table, where) {
      return call('remove', { table, where }) as number;
    },
    aggregate(table, query) {
      return call('aggregate', { table, ...query });
    },
    batch(operations) {
      const result = call('batch', { operations }) as { results: unknown[] };
      return result.results;
    },
    transaction(operations) {
      const result = call('transaction', { operations }) as {
        results: unknown[];
      };
      return result.results;
    },
  };

  const kv: StorageKV = {
    set(key, value) {
      return call('kv_set', { key, value }) as boolean;
    },
    get(key) {
      const value = call('kv_get', { key });
      return value === null ? null : value;
    },
    delete(key) {
      return call('kv_delete', { key }) as number;
    },
  };

  return Object.freeze({
    declare(declaration: StorageDeclaration) {
      if (!recordDeclaration) throw Error();
      recordDeclaration(declaration);
    },
    db: Object.freeze(db),
    kv: Object.freeze(kv),
  });
}
