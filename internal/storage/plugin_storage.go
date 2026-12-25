package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	PluginStorageOwnersTable = "plugin_storage_owners"
	PluginStorageTablesTable = "plugin_storage_tables"
	PluginStorageKVTable     = "plugin_storage_kv"

	// Phase 3B resource metadata. Assets are deduplicated physically per
	// instance while references remain private to their owning plugin.
	PluginAssetBlobsTable     = "plugin_asset_blobs"
	PluginAssetRefsTable      = "plugin_asset_refs"
	PluginResourceQuotasTable = "plugin_resource_quotas"

	pluginStoragePhysicalPrefix = "plugin_storage_t_"
	pluginStorageIndexPrefix    = "plugin_storage_i_"
)

var pluginStorageLogicalName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,47}$`)

var (
	pluginStorageMetadataLayouts = map[string]string{
		PluginStorageOwnersTable: "instance_id=text plugin_id=text storage_version=bigint",
		PluginStorageTablesTable: "instance_id=text plugin_id=text logical_name=text physical_name=text schema_json=text",
		PluginStorageKVTable:     "instance_id=text plugin_id=text key=text value_json=text",
	}
	pluginStorageResourceLayouts = map[string]string{
		PluginAssetBlobsTable:     "instance_id=text content_hash=text size=bigint ref_count=bigint",
		PluginAssetRefsTable:      "instance_id=text plugin_id=text ref_id=text content_hash=text size=bigint",
		PluginResourceQuotasTable: "instance_id=text plugin_id=text limit_bytes=bigint",
	}
)

// PluginStoragePhysicalTable derives the only physical table name the built-in
// storage plugin is allowed to use for one instance/plugin/logical table. The
// derivation is deterministic and used both by the plugin and by deletion
// verification; callers must never trust a stored physical name or a prefix.
func PluginStoragePhysicalTable(instanceID, pluginID, logicalName string) string {
	h := sha256.New()
	for _, part := range []string{instanceID, pluginID, logicalName} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return pluginStoragePhysicalPrefix + hex.EncodeToString(h.Sum(nil))[:32]
}

// PluginStorageIndexName derives the deterministic physical index name.
func PluginStorageIndexName(physicalTable, kind string, fields []string, unique bool) string {
	parts := append([]string{physicalTable, kind}, fields...)
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	suffix := "n"
	if unique {
		suffix = "u"
	}
	return pluginStorageIndexPrefix + hex.EncodeToString(h.Sum(nil))[:32] + suffix
}

func validPluginStorageLogicalName(name string) bool {
	return pluginStorageLogicalName.MatchString(name)
}

// verifiedPluginStorageTables returns the exact set of native plugin storage
// tables that may be recognized as known during instance deletion. Metadata
// tables must have their exact expected layouts, and every physical table must
// be backed by a catalog row whose recomputed name matches its stored name.
func (d *DB) verifiedPluginStorageTables(ctx context.Context, q schemaReader, schema string, tables []string) (map[string]bool, error) {
	existing := make(map[string]bool, len(tables))
	for _, table := range tables {
		existing[table] = true
	}
	lookup := func(name string) (string, bool) {
		if existing[name] {
			return name, true
		}
		if d.Backend == SQLite {
			for table := range existing {
				if strings.EqualFold(table, name) {
					return table, true
				}
			}
		}
		return "", false
	}
	allowed := make(map[string]bool)
	_, hasCatalog := lookup(PluginStorageTablesTable)
	if hasCatalog {
		for name, layout := range pluginStorageMetadataLayouts {
			actual, ok := lookup(name)
			if !ok {
				return nil, fmt.Errorf("plugin storage metadata table %q is missing", name)
			}
			if _, err := d.matchColumns(ctx, q, actual, layout); err != nil {
				return nil, fmt.Errorf("plugin storage metadata table %q has an unrecognized layout: %w", name, err)
			}
			allowed[actual] = true
		}
		qualified := PluginStorageTablesTable
		if schema != "" {
			qualified = quoteSchemaIdentifier(schema) + "." + quoteSchemaIdentifier(PluginStorageTablesTable)
		}
		rows, err := q.QueryContext(ctx, `SELECT instance_id, plugin_id, logical_name, physical_name FROM `+qualified)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var instanceID, pluginID, logical, stored string
			if err := rows.Scan(&instanceID, &pluginID, &logical, &stored); err != nil {
				return nil, err
			}
			if instanceID == "" || pluginID == "" || !validPluginStorageLogicalName(logical) {
				return nil, errors.New("plugin storage catalog contains an invalid owner or logical table name")
			}
			expected := PluginStoragePhysicalTable(instanceID, pluginID, logical)
			if stored != expected {
				return nil, fmt.Errorf("plugin storage catalog physical name %q does not match verified name %q", stored, expected)
			}
			if actual, ok := lookup(expected); ok {
				allowed[actual] = true
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	// Resource metadata tables are created lazily by the builtins and may be
	// absent on databases that only used the Phase 3A storage service.
	for name, layout := range pluginStorageResourceLayouts {
		actual, ok := lookup(name)
		if !ok {
			continue
		}
		if _, err := d.matchColumns(ctx, q, actual, layout); err != nil {
			return nil, fmt.Errorf("plugin resource metadata table %q has an unrecognized layout: %w", name, err)
		}
		allowed[actual] = true
	}
	return allowed, nil
}
