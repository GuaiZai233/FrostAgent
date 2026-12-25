package pluginresources

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"

	"github.com/GuaiZai233/FrostAgent/internal/pluginlife"
	"github.com/GuaiZai233/FrostAgent/internal/pluginquota"
	"github.com/GuaiZai233/FrostAgent/internal/storage"
)

func decodeInput(input any, dst any) error {
	raw, err := json.Marshal(input)
	if err != nil {
		return fmt.Errorf("%w: %v", pluginquota.ErrInvalid, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("%w: %v", pluginquota.ErrInvalid, err)
	}
	if decoder.More() {
		return pluginquota.ErrInvalid
	}
	return nil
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

// Definitions builds the three separate native builtins. The host supplies the
// shared database, instance directory, instance identity and quota manager;
// each builtin is disableable and pluginlife refuses to uninstall it.
func Definitions(db *storage.DB, instanceDir, instanceID, version string, quota *pluginquota.Manager) ([]pluginlife.Definition, error) {
	files, err := NewFilesService(instanceDir, instanceID, quota)
	if err != nil {
		return nil, err
	}
	assets, err := NewAssetsService(db, instanceDir, instanceID, quota)
	if err != nil {
		return nil, err
	}
	cache := NewCacheService()
	if version == "" {
		version = "builtin"
	}
	return []pluginlife.Definition{
		{
			ID: FilesPluginID, Version: version, Source: pluginlife.Native,
			ProvidesServices: []string{FilesServiceName},
			Activate: func(ctx context.Context, run *pluginlife.Run) error {
				if err := files.Cleanup(ctx); err != nil {
					return err
				}
				return run.ProvideService(FilesServiceName, filesOperations(files))
			},
		},
		{
			ID: AssetsPluginID, Version: version, Source: pluginlife.Native,
			ProvidesServices: []string{AssetsServiceName},
			Activate: func(ctx context.Context, run *pluginlife.Run) error {
				if err := assets.Cleanup(ctx); err != nil {
					return err
				}
				return run.ProvideService(AssetsServiceName, assetsOperations(assets))
			},
		},
		{
			ID: CachePluginID, Version: version, Source: pluginlife.Native,
			ProvidesServices: []string{CacheServiceName},
			Activate: func(_ context.Context, run *pluginlife.Run) error {
				return run.ProvideService(CacheServiceName, cacheOperations(cache))
			},
		},
	}, nil
}

// FilesClient is the Go business-plugin view of the public files service.
type FilesClient struct{ service pluginlife.Service }

func FilesForRun(run *pluginlife.Run) FilesClient {
	if run == nil {
		return FilesClient{}
	}
	return FilesClient{service: run.ServiceByName(FilesServiceName)}
}

func (c FilesClient) Mkdir(ctx context.Context, path string) error {
	_, err := c.service.CallOperation(ctx, "mkdir", FilesPathRequest{Path: path})
	return err
}

func (c FilesClient) Write(ctx context.Context, path string, data []byte) (int64, error) {
	value, err := c.service.CallOperation(ctx, "write", FilesWriteRequest{Path: path, DataBase64: base64.StdEncoding.EncodeToString(data)})
	if err != nil {
		return 0, err
	}
	var size int64
	if err := decodeResult(value, &size); err != nil {
		return 0, err
	}
	return size, nil
}

func (c FilesClient) Read(ctx context.Context, path string) ([]byte, error) {
	value, err := c.service.CallOperation(ctx, "read", FilesPathRequest{Path: path})
	if err != nil {
		return nil, err
	}
	var encoded string
	if err := decodeResult(value, &encoded); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(encoded)
}

func (c FilesClient) List(ctx context.Context, path string) ([]FileEntry, error) {
	value, err := c.service.CallOperation(ctx, "list", FilesPathRequest{Path: path})
	if err != nil {
		return nil, err
	}
	var entries []FileEntry
	if err := decodeResult(value, &entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func (c FilesClient) Move(ctx context.Context, from, to string) error {
	_, err := c.service.CallOperation(ctx, "move", FilesMoveRequest{From: from, To: to})
	return err
}

func (c FilesClient) Remove(ctx context.Context, path string) (bool, error) {
	value, err := c.service.CallOperation(ctx, "remove", FilesPathRequest{Path: path})
	if err != nil {
		return false, err
	}
	var removed bool
	if err := decodeResult(value, &removed); err != nil {
		return false, err
	}
	return removed, nil
}

// AssetsClient is the Go business-plugin view of the public assets service.
type AssetsClient struct{ service pluginlife.Service }

func AssetsForRun(run *pluginlife.Run) AssetsClient {
	if run == nil {
		return AssetsClient{}
	}
	return AssetsClient{service: run.ServiceByName(AssetsServiceName)}
}

func (c AssetsClient) Put(ctx context.Context, data []byte) (string, error) {
	value, err := c.service.CallOperation(ctx, "put", AssetsPutRequest{DataBase64: base64.StdEncoding.EncodeToString(data)})
	if err != nil {
		return "", err
	}
	var ref string
	if err := decodeResult(value, &ref); err != nil {
		return "", err
	}
	return ref, nil
}

func (c AssetsClient) Get(ctx context.Context, ref string) ([]byte, error) {
	value, err := c.service.CallOperation(ctx, "get", AssetsRefRequest{Ref: ref})
	if err != nil {
		return nil, err
	}
	var encoded string
	if err := decodeResult(value, &encoded); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(encoded)
}

func (c AssetsClient) Remove(ctx context.Context, ref string) (bool, error) {
	value, err := c.service.CallOperation(ctx, "remove", AssetsRefRequest{Ref: ref})
	if err != nil {
		return false, err
	}
	var removed bool
	if err := decodeResult(value, &removed); err != nil {
		return false, err
	}
	return removed, nil
}

// CacheClient is the Go business-plugin view of the public cache service.
type CacheClient struct{ service pluginlife.Service }

func CacheForRun(run *pluginlife.Run) CacheClient {
	if run == nil {
		return CacheClient{}
	}
	return CacheClient{service: run.ServiceByName(CacheServiceName)}
}

func (c CacheClient) Set(ctx context.Context, key string, value any, ttlMilliseconds int64) error {
	_, err := c.service.CallOperation(ctx, "set", CacheSetRequest{Key: key, Value: value, TTLMilliseconds: ttlMilliseconds})
	return err
}

func (c CacheClient) Get(ctx context.Context, key string) (any, error) {
	value, err := c.service.CallOperation(ctx, "get", CacheKeyRequest{Key: key})
	if err != nil {
		return nil, err
	}
	var out any
	if err := decodeResult(value, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c CacheClient) Delete(ctx context.Context, key string) (bool, error) {
	value, err := c.service.CallOperation(ctx, "delete", CacheKeyRequest{Key: key})
	if err != nil {
		return false, err
	}
	var removed bool
	if err := decodeResult(value, &removed); err != nil {
		return false, err
	}
	return removed, nil
}

func (c CacheClient) Clear(ctx context.Context) (int64, error) {
	value, err := c.service.CallOperation(ctx, "clear", struct{}{})
	if err != nil {
		return 0, err
	}
	var count int64
	if err := decodeResult(value, &count); err != nil {
		return 0, err
	}
	return count, nil
}
