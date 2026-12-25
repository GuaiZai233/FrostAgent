package pluginstorage

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
)

// Client is the Go business-plugin view of the public storage service. It only
// calls the same named operations as controlled TypeScript callers; it never
// exposes the database handle or SQL.
type Client struct {
	service pluginlife.Service
}

// ForRun binds a client to the storage service required by one plugin run.
func ForRun(run *pluginlife.Run) Client {
	if run == nil {
		return Client{}
	}
	return Client{service: run.ServiceByName(ServiceName)}
}

func (c Client) call(ctx context.Context, operation string, input any) (any, error) {
	return c.service.CallOperation(ctx, operation, input)
}

func decodeResult(value any, dst any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	var generic any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&generic); err != nil {
		return err
	}
	normalized := normalizeDecoded(generic)
	switch target := dst.(type) {
	case *map[string]any:
		if value, ok := normalized.(map[string]any); ok {
			*target = value
			return nil
		}
	case *[]map[string]any:
		if list, ok := normalized.([]any); ok {
			rows := make([]map[string]any, 0, len(list))
			for _, item := range list {
				if row, ok := item.(map[string]any); ok {
					rows = append(rows, row)
				}
			}
			*target = rows
			return nil
		}
	}
	raw, err = json.Marshal(normalized)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func normalizeDecoded(value any) any {
	switch v := value.(type) {
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i
		}
		if f, err := v.Float64(); err == nil {
			return f
		}
		return v.String()
	case map[string]any:
		for key, item := range v {
			v[key] = normalizeDecoded(item)
		}
		return v
	case []any:
		for i, item := range v {
			v[i] = normalizeDecoded(item)
		}
		return v
	default:
		return value
	}
}

func (c Client) Define(ctx context.Context, table string, fields map[string]any, options DefineOptions) (TableSchema, error) {
	value, err := c.call(ctx, "define", DefineRequest{Table: table, Fields: fields, Options: options})
	if err != nil {
		return TableSchema{}, err
	}
	var result TableSchema
	if err := decodeResult(value, &result); err != nil {
		return TableSchema{}, err
	}
	return result, nil
}

// Declare applies one plugin-level versioned declaration containing all of the
// plugin's tables and sequential migrations.
func (c Client) Declare(ctx context.Context, declaration DeclareRequest) (DeclareResult, error) {
	value, err := c.call(ctx, "declare", declaration)
	if err != nil {
		return DeclareResult{}, err
	}
	var result DeclareResult
	if err := decodeResult(value, &result); err != nil {
		return DeclareResult{}, err
	}
	return result, nil
}

func (c Client) Create(ctx context.Context, table string, values map[string]any) (map[string]any, error) {
	value, err := c.call(ctx, "create", CreateRequest{Table: table, Values: values})
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := decodeResult(value, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (c Client) Select(ctx context.Context, table string, query SelectRequest) ([]map[string]any, error) {
	query.Table = table
	value, err := c.call(ctx, "select", query)
	if err != nil {
		return nil, err
	}
	var result []map[string]any
	if err := decodeResult(value, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func (c Client) Update(ctx context.Context, table string, where any, values map[string]any) (int64, error) {
	value, err := c.call(ctx, "update", UpdateRequest{Table: table, Where: where, Values: values})
	if err != nil {
		return 0, err
	}
	var count int64
	if err := decodeResult(value, &count); err != nil {
		return 0, err
	}
	return count, nil
}

func (c Client) Remove(ctx context.Context, table string, where any) (int64, error) {
	value, err := c.call(ctx, "remove", RemoveRequest{Table: table, Where: where})
	if err != nil {
		return 0, err
	}
	var count int64
	if err := decodeResult(value, &count); err != nil {
		return 0, err
	}
	return count, nil
}

func (c Client) Aggregate(ctx context.Context, table string, request AggregateRequest) (any, error) {
	request.Table = table
	return c.call(ctx, "aggregate", request)
}

func (c Client) Batch(ctx context.Context, operations []Operation) ([]any, error) {
	value, err := c.call(ctx, "batch", BatchRequest{Operations: operations})
	if err != nil {
		return nil, err
	}
	var result struct {
		Results []any `json:"results"`
	}
	if err := decodeResult(value, &result); err != nil {
		return nil, err
	}
	return result.Results, nil
}

func (c Client) Transaction(ctx context.Context, operations []Operation) ([]any, error) {
	value, err := c.call(ctx, "transaction", TransactionRequest{Operations: operations})
	if err != nil {
		return nil, err
	}
	var result struct {
		Results []any `json:"results"`
	}
	if err := decodeResult(value, &result); err != nil {
		return nil, err
	}
	return result.Results, nil
}

func (c Client) KVSet(ctx context.Context, key string, value any) error {
	_, err := c.call(ctx, "kv_set", KVSetRequest{Key: key, Value: value})
	return err
}

func (c Client) KVGet(ctx context.Context, key string) (any, error) {
	return c.call(ctx, "kv_get", KVGetRequest{Key: key})
}

func (c Client) KVDelete(ctx context.Context, key string) (int64, error) {
	value, err := c.call(ctx, "kv_delete", KVDeleteRequest{Key: key})
	if err != nil {
		return 0, err
	}
	var count int64
	if err := decodeResult(value, &count); err != nil {
		return 0, err
	}
	return count, nil
}
