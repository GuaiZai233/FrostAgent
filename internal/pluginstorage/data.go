package pluginstorage

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

func validateFieldList(schema *tableSchema, fields []string) error {
	for _, name := range fields {
		if !schema.Fields[name].valid() {
			return fmt.Errorf("%w: unknown field %q", ErrInvalid, name)
		}
	}
	return nil
}

func normalizeValues(schema *tableSchema, values map[string]any, creating bool) (map[string]any, error) {
	out := make(map[string]any, len(values))
	for name, raw := range values {
		field := schema.Fields[name]
		if field == nil {
			return nil, fmt.Errorf("%w: unknown field %q", ErrInvalid, name)
		}
		if !creating && schema.Primary == name {
			// Primary updates are rejected by the update path with a clear error;
			// normalizing here keeps validation identical.
		}
		if creating && schema.AutoInc && schema.Primary == name && raw == nil {
			continue
		}
		value, err := normalizeValue(field, raw)
		if err != nil {
			return nil, err
		}
		out[name] = value
	}
	return out, nil
}

func normalizeValue(field *fieldDef, raw any) (any, error) {
	if raw == nil {
		if field.Nullable {
			return nil, nil
		}
		return nil, fmt.Errorf("%w: field %q is not nullable", ErrInvalid, field.Name)
	}
	if number, ok := raw.(json.Number); ok {
		if typeCategory(field.Type) == "float" {
			value, err := number.Float64()
			if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
				return nil, fmt.Errorf("%w: invalid number for %q", ErrInvalid, field.Name)
			}
			return value, nil
		}
		if typeCategory(field.Type) == "integer" {
			if strings.ContainsAny(number.String(), ".eE") {
				value, err := number.Float64()
				if err != nil || math.Trunc(value) != value {
					return nil, fmt.Errorf("%w: field %q requires an integer", ErrInvalid, field.Name)
				}
				if field.Type == "unsigned" && value < 0 {
					return nil, fmt.Errorf("%w: field %q requires an unsigned integer", ErrInvalid, field.Name)
				}
				if value > math.MaxInt64 || value < math.MinInt64 {
					return nil, fmt.Errorf("%w: field %q is out of range", ErrInvalid, field.Name)
				}
				return int64(value), nil
			}
			value, err := number.Int64()
			if err != nil {
				return nil, fmt.Errorf("%w: field %q requires an integer", ErrInvalid, field.Name)
			}
			if field.Type == "unsigned" && value < 0 {
				return nil, fmt.Errorf("%w: field %q requires an unsigned integer", ErrInvalid, field.Name)
			}
			return value, nil
		}
		return nil, fmt.Errorf("%w: field %q has an incompatible value type", ErrInvalid, field.Name)
	}
	if field.Type == "json" {
		encoded, err := json.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("%w: field %q requires valid JSON", ErrInvalid, field.Name)
		}
		return string(encoded), nil
	}
	switch typeCategory(field.Type) {
	case "text":
		text, ok := raw.(string)
		if !ok {
			return nil, fmt.Errorf("%w: field %q requires a string", ErrInvalid, field.Name)
		}
		return text, nil
	case "integer":
		switch v := raw.(type) {
		case int:
			if field.Type == "unsigned" && v < 0 {
				return nil, fmt.Errorf("%w: field %q requires an unsigned integer", ErrInvalid, field.Name)
			}
			return int64(v), nil
		case int64:
			if field.Type == "unsigned" && v < 0 {
				return nil, fmt.Errorf("%w: field %q requires an unsigned integer", ErrInvalid, field.Name)
			}
			return v, nil
		case float64:
			if math.Trunc(v) != v {
				return nil, fmt.Errorf("%w: field %q requires an integer", ErrInvalid, field.Name)
			}
			if field.Type == "unsigned" && v < 0 {
				return nil, fmt.Errorf("%w: field %q requires an unsigned integer", ErrInvalid, field.Name)
			}
			if v > math.MaxInt64 || v < math.MinInt64 {
				return nil, fmt.Errorf("%w: field %q is out of range", ErrInvalid, field.Name)
			}
			return int64(v), nil
		case string:
			parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%w: field %q requires an integer", ErrInvalid, field.Name)
			}
			if field.Type == "unsigned" && parsed < 0 {
				return nil, fmt.Errorf("%w: field %q requires an unsigned integer", ErrInvalid, field.Name)
			}
			return parsed, nil
		default:
			return nil, fmt.Errorf("%w: field %q requires an integer", ErrInvalid, field.Name)
		}
	case "float":
		switch v := raw.(type) {
		case int:
			return float64(v), nil
		case int64:
			return float64(v), nil
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return nil, fmt.Errorf("%w: invalid number for %q", ErrInvalid, field.Name)
			}
			return v, nil
		case string:
			parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil || math.IsNaN(parsed) || math.IsInf(parsed, 0) {
				return nil, fmt.Errorf("%w: field %q requires a number", ErrInvalid, field.Name)
			}
			return parsed, nil
		default:
			return nil, fmt.Errorf("%w: field %q requires a number", ErrInvalid, field.Name)
		}
	case "boolean":
		b, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("%w: field %q requires a boolean", ErrInvalid, field.Name)
		}
		return b, nil
	}
	// JSON fields accept any JSON value; marshal it to stored text.
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: field %q requires valid JSON", ErrInvalid, field.Name)
	}
	return string(encoded), nil
}

func toDBValue(field *fieldDef, value any) any {
	if value == nil {
		return nil
	}
	if field.Type == "boolean" {
		if b, ok := value.(bool); ok {
			if b {
				return true
			}
			return false
		}
	}
	if field.Type == "json" {
		if text, ok := value.(string); ok {
			return text
		}
	}
	return value
}

func decodeDBValue(field *fieldDef, value any) (any, error) {
	if value == nil {
		return nil, nil
	}
	switch typeCategory(field.Type) {
	case "boolean":
		switch v := value.(type) {
		case bool:
			return v, nil
		case int64:
			return v != 0, nil
		case []byte:
			text := strings.ToLower(string(v))
			return text == "1" || text == "true", nil
		case string:
			text := strings.ToLower(v)
			return text == "1" || text == "true", nil
		}
		return nil, fmt.Errorf("%w: corrupt boolean value", ErrInvalid)
	case "integer":
		switch v := value.(type) {
		case int64:
			return v, nil
		case int:
			return int64(v), nil
		case float64:
			return int64(v), nil
		case []byte:
			return strconv.ParseInt(string(v), 10, 64)
		case string:
			return strconv.ParseInt(v, 10, 64)
		}
		return nil, fmt.Errorf("%w: corrupt integer value", ErrInvalid)
	case "float":
		switch v := value.(type) {
		case float64:
			return v, nil
		case int64:
			return float64(v), nil
		case []byte:
			return strconv.ParseFloat(string(v), 64)
		case string:
			return strconv.ParseFloat(v, 64)
		}
		return nil, fmt.Errorf("%w: corrupt float value", ErrInvalid)
	case "text":
		var text string
		switch v := value.(type) {
		case string:
			text = v
		case []byte:
			text = string(v)
		default:
			text = fmt.Sprint(value)
		}
		if field.Type == "json" {
			var decoded any
			if err := json.Unmarshal([]byte(text), &decoded); err != nil {
				return nil, fmt.Errorf("%w: corrupt json value", ErrInvalid)
			}
			return decoded, nil
		}
		return text, nil
	}
	return value, nil
}

func convertFromDB(field *fieldDef, value any) any {
	if field == nil {
		return value
	}
	converted, err := decodeDBValue(field, value)
	if err != nil {
		return value
	}
	return converted
}

func rowToOutput(schema *tableSchema, row map[string]any) map[string]any {
	out := make(map[string]any, len(schema.Fields))
	for name, field := range schema.Fields {
		if value, ok := row[name]; ok {
			out[name] = convertFromDB(field, value)
		} else if field.HasDefault {
			out[name] = convertFromDB(field, field.Default)
		} else {
			out[name] = nil
		}
	}
	return out
}

func normalizeJSONNumber(value any) any {
	if number, ok := value.(json.Number); ok {
		if value, err := number.Int64(); err == nil {
			return value
		}
		if value, err := number.Float64(); err == nil {
			return value
		}
	}
	return value
}

func bounds(limit, offset int) (int, int, error) {
	if limit < 0 || offset < 0 {
		return 0, 0, fmt.Errorf("%w: limit and offset must be non-negative", ErrInvalid)
	}
	if limit > 1000 {
		return 0, 0, fmt.Errorf("%w: limit exceeds maximum of 1000", ErrInvalid)
	}
	return limit, offset, nil
}

func buildOrder(schema *tableSchema, raw any) (string, error) {
	if raw == nil {
		return "", nil
	}
	var terms []string
	add := func(field, direction string) error {
		if !schema.Fields[field].valid() {
			return fmt.Errorf("%w: unknown order field %q", ErrInvalid, field)
		}
		direction = strings.ToUpper(strings.TrimSpace(direction))
		if direction == "" {
			direction = "ASC"
		}
		if direction != "ASC" && direction != "DESC" {
			return fmt.Errorf("%w: invalid order direction", ErrInvalid)
		}
		terms = append(terms, quoteIdent(field)+" "+direction)
		return nil
	}
	switch value := raw.(type) {
	case string:
		for _, part := range strings.Split(value, ",") {
			fields := strings.Fields(part)
			if len(fields) == 0 || len(fields) > 2 {
				return "", fmt.Errorf("%w: invalid order term", ErrInvalid)
			}
			direction := ""
			if len(fields) == 2 {
				direction = fields[1]
			}
			if err := add(fields[0], direction); err != nil {
				return "", err
			}
		}
	case []any:
		for _, item := range value {
			switch term := item.(type) {
			case string:
				if err := add(term, ""); err != nil {
					return "", err
				}
			case map[string]any:
				field, _ := term["field"].(string)
				if field == "" {
					if f, ok := term["Field"].(string); ok {
						field = f
					}
				}
				if field == "" {
					return "", fmt.Errorf("%w: order term requires field", ErrInvalid)
				}
				direction := ""
				if v, ok := term["desc"].(bool); ok && v {
					direction = "DESC"
				}
				if v, ok := term["dir"].(string); ok {
					direction = v
				}
				if err := add(field, direction); err != nil {
					return "", err
				}
			default:
				return "", fmt.Errorf("%w: invalid order term", ErrInvalid)
			}
		}
	default:
		return "", fmt.Errorf("%w: invalid order", ErrInvalid)
	}
	return strings.Join(terms, ", "), nil
}

type whereBuilder struct {
	schema *tableSchema
	args   []any
}

func buildWhere(schema *tableSchema, raw any) (string, []any, error) {
	if raw == nil {
		return "", nil, nil
	}
	builder := &whereBuilder{schema: schema}
	sql, err := builder.build(raw)
	if err != nil {
		return "", nil, err
	}
	return sql, builder.args, nil
}

func (b *whereBuilder) arg(value any) (string, error) {
	b.args = append(b.args, value)
	if len(b.args) > 1000 {
		return "", fmt.Errorf("%w: too many where arguments", ErrInvalid)
	}
	return "?", nil
}

func (b *whereBuilder) build(raw any) (string, error) {
	switch value := raw.(type) {
	case map[string]any:
		if len(value) == 0 {
			return "", nil
		}
		if len(value) == 1 {
			if and, ok := value["and"]; ok {
				return b.group(and, " AND ")
			}
			if or, ok := value["or"]; ok {
				return b.group(or, " OR ")
			}
		}
		if hasConditionKeys(value) {
			return b.buildLeaf(value)
		}
		return b.buildConditionsMap(value)
	case []any:
		if len(value) == 0 {
			return "", nil
		}
		parts := make([]string, 0, len(value))
		for _, item := range value {
			part, err := b.build(item)
			if err != nil {
				return "", err
			}
			if part == "" {
				continue
			}
			parts = append(parts, "("+part+")")
		}
		if len(parts) == 0 {
			return "", nil
		}
		return strings.Join(parts, " AND "), nil
	default:
		return "", fmt.Errorf("%w: invalid where clause", ErrInvalid)
	}
}

func hasConditionKeys(value map[string]any) bool {
	_, field := value["field"]
	_, Field := value["Field"]
	_, op := value["op"]
	_, Op := value["Op"]
	return field || Field || op || Op
}

func (b *whereBuilder) group(raw any, join string) (string, error) {
	list, ok := raw.([]any)
	if !ok {
		return "", fmt.Errorf("%w: logical group must be an array", ErrInvalid)
	}
	parts := make([]string, 0, len(list))
	for _, item := range list {
		part, err := b.build(item)
		if err != nil {
			return "", err
		}
		if part != "" {
			parts = append(parts, "("+part+")")
		}
	}
	return strings.Join(parts, join), nil
}

func (b *whereBuilder) buildConditionsMap(values map[string]any) (string, error) {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sortStrings(keys)
	parts := make([]string, 0, len(keys))
	for _, field := range keys {
		value := values[field]
		if !b.schema.Fields[field].valid() {
			return "", fmt.Errorf("%w: unknown where field %q", ErrInvalid, field)
		}
		if value == nil {
			parts = append(parts, quoteIdent(field)+" IS NULL")
			continue
		}
		normalized, err := normalizeValue(b.schema.Fields[field], value)
		if err != nil {
			return "", err
		}
		placeholder, err := b.arg(toDBValue(b.schema.Fields[field], normalized))
		if err != nil {
			return "", err
		}
		parts = append(parts, quoteIdent(field)+" = "+placeholder)
	}
	return strings.Join(parts, " AND "), nil
}

func (b *whereBuilder) buildLeaf(value map[string]any) (string, error) {
	field, _ := value["field"].(string)
	if field == "" {
		if v, ok := value["Field"].(string); ok {
			field = v
		}
	}
	if !b.schema.Fields[field].valid() {
		return "", fmt.Errorf("%w: unknown where field %q", ErrInvalid, field)
	}
	op, _ := value["op"].(string)
	if op == "" {
		if v, ok := value["Op"].(string); ok {
			op = v
		}
	}
	if op == "" {
		op = "eq"
	}
	op = strings.ToLower(op)
	rawValue, hasValue := value["value"]
	if !hasValue {
		rawValue, hasValue = value["Value"]
	}
	fieldDef := b.schema.Fields[field]
	column := quoteIdent(field)
	switch op {
	case "eq", "=":
		if !hasValue {
			return "", fmt.Errorf("%w: eq requires value", ErrInvalid)
		}
		if rawValue == nil {
			return column + " IS NULL", nil
		}
		normalized, err := normalizeValue(fieldDef, rawValue)
		if err != nil {
			return "", err
		}
		placeholder, err := b.arg(toDBValue(fieldDef, normalized))
		if err != nil {
			return "", err
		}
		return column + " = " + placeholder, nil
	case "ne", "!=":
		if !hasValue {
			return "", fmt.Errorf("%w: ne requires value", ErrInvalid)
		}
		if rawValue == nil {
			return column + " IS NOT NULL", nil
		}
		normalized, err := normalizeValue(fieldDef, rawValue)
		if err != nil {
			return "", err
		}
		placeholder, err := b.arg(toDBValue(fieldDef, normalized))
		if err != nil {
			return "", err
		}
		return column + " <> " + placeholder, nil
	case "gt", "gte", "lt", "lte":
		if !hasValue {
			return "", fmt.Errorf("%w: %s requires value", ErrInvalid, op)
		}
		normalized, err := normalizeValue(fieldDef, rawValue)
		if err != nil {
			return "", err
		}
		placeholder, err := b.arg(toDBValue(fieldDef, normalized))
		if err != nil {
			return "", err
		}
		symbol := map[string]string{"gt": ">", "gte": ">=", "lt": "<", "lte": "<="}[op]
		return column + " " + symbol + " " + placeholder, nil
	case "like":
		text, ok := rawValue.(string)
		if !ok || typeCategory(fieldDef.Type) != "text" || fieldDef.Type == "json" {
			return "", fmt.Errorf("%w: like requires a text field and string value", ErrInvalid)
		}
		placeholder, err := b.arg(text)
		if err != nil {
			return "", err
		}
		return column + " LIKE " + placeholder, nil
	case "isnull":
		return column + " IS NULL", nil
	case "notnull":
		return column + " IS NOT NULL", nil
	case "in", "notin":
		list, ok := rawValue.([]any)
		if !ok || len(list) == 0 || len(list) > 1000 {
			return "", fmt.Errorf("%w: %s requires a non-empty array", ErrInvalid, op)
		}
		placeholders := make([]string, 0, len(list))
		for _, item := range list {
			if item == nil {
				return "", fmt.Errorf("%w: null is not allowed in in/notIn", ErrInvalid)
			}
			normalized, err := normalizeValue(fieldDef, item)
			if err != nil {
				return "", err
			}
			placeholder, err := b.arg(toDBValue(fieldDef, normalized))
			if err != nil {
				return "", err
			}
			placeholders = append(placeholders, placeholder)
		}
		operator := "IN"
		if op == "notin" {
			operator = "NOT IN"
		}
		return column + " " + operator + " (" + strings.Join(placeholders, ", ") + ")", nil
	case "between":
		list, ok := rawValue.([]any)
		if !ok || len(list) != 2 {
			return "", fmt.Errorf("%w: between requires two values", ErrInvalid)
		}
		low, err := normalizeValue(fieldDef, list[0])
		if err != nil {
			return "", err
		}
		high, err := normalizeValue(fieldDef, list[1])
		if err != nil {
			return "", err
		}
		first, err := b.arg(toDBValue(fieldDef, low))
		if err != nil {
			return "", err
		}
		second, err := b.arg(toDBValue(fieldDef, high))
		if err != nil {
			return "", err
		}
		return column + " BETWEEN " + first + " AND " + second, nil
	default:
		return "", fmt.Errorf("%w: unsupported where op %q", ErrInvalid, op)
	}
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
