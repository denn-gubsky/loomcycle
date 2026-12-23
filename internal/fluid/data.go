package fluid

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// A surface's data model (RFC HR §1): a JSON object stored beside the tree,
// with a revision of its own. Nodes read values from it by JSON Pointer
// (their "from" bindings), so a number can change without a new tree. A
// data write never changes the tree's revision.

// Bounds of a data model. The byte bound is an operator setting
// (workspace.surface.max_data_bytes); these are its default and ceiling.
const (
	DefaultMaxDataBytes = 64 << 10
	MaxMaxDataBytes     = 1 << 20
	// MaxAppend is the longest array an append keeps, and its default max.
	MaxAppend = 1000
	// MaxDataOps bounds one batch of data ops, as MaxPatchOps bounds a patch.
	MaxDataOps = 500
	// MaxDataDepth bounds how deep the values nest, the root object being
	// depth 1, so no write builds a model the page would walk forever.
	MaxDataDepth = 32
	// MaxPointerBytes bounds one JSON Pointer.
	MaxPointerBytes = 512
)

// FeedsKey is the top-level key the core keeps each feed's status under
// (RFC HR §3.2). Only the core writes there.
const FeedsKey = "_feeds"

// Data op kinds.
const (
	DataSet    = "set"
	DataAppend = "append"
	DataRemove = "remove"
)

// Codes a DataError carries. They are stable: the Surface tool reports them
// to the agent as they are.
const (
	DataCodeInvalidOp      = "invalid_op"
	DataCodeInvalidPointer = "invalid_pointer"
	DataCodeNotAContainer  = "not_a_container"
	DataCodeNoPath         = "no_path"
	DataCodeNotAnArray     = "not_an_array"
	DataCodeTooLarge       = "too_large"
	DataCodeTooDeep        = "too_deep"
	DataCodeStaleRev       = "stale_rev"
	DataCodeReservedPath   = "reserved_path"
)

// DataError is a refused data write, with the code that names why. It
// wraps ErrInvalid, as every refusal of the package does.
type DataError struct {
	Code string
	Msg  string
}

func (e *DataError) Error() string { return ErrInvalid.Error() + ": " + e.Msg }

func (e *DataError) Unwrap() error { return ErrInvalid }

func dataErrorf(code, format string, a ...any) error {
	return &DataError{Code: code, Msg: fmt.Sprintf(format, a...)}
}

// DataErrorCode is err's code, or "" when err is no DataError.
func DataErrorCode(err error) string {
	var de *DataError
	if errors.As(err, &de) {
		return de.Code
	}
	return ""
}

// Data is a surface's data model. Values holds what encoding/json decodes
// with UseNumber: numbers stay json.Number, so a large integer is kept as
// the writer sent it, never rounded through float64.
type Data struct {
	Rev    int            `json:"rev"`
	Values map[string]any `json:"values"`
}

// MarshalJSON writes an empty model's values as {}, never null.
func (d Data) MarshalJSON() ([]byte, error) {
	values := d.Values
	if values == nil {
		values = map[string]any{}
	}
	return json.Marshal(struct {
		Rev    int            `json:"rev"`
		Values map[string]any `json:"values"`
	}{d.Rev, values})
}

// UnmarshalJSON is ParseData, so a model read by encoding/json keeps its
// numbers exact too.
func (d *Data) UnmarshalJSON(raw []byte) error {
	p, err := ParseData(raw)
	if err != nil {
		return err
	}
	*d = p
	return nil
}

// ParseData reads a stored data model. Nothing stored (empty or null) is
// the empty model at revision 0.
func ParseData(raw []byte) (Data, error) {
	if isNull(raw) {
		return Data{Values: map[string]any{}}, nil
	}
	var stored struct {
		Rev    int             `json:"rev"`
		Values json.RawMessage `json:"values"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return Data{}, invalidf("stored data: %v", err)
	}
	d := Data{Rev: stored.Rev, Values: map[string]any{}}
	if isNull(stored.Values) {
		return d, nil
	}
	v, err := decodeValue(stored.Values)
	if err != nil {
		return Data{}, invalidf("stored data: %v", err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return Data{}, invalidf("stored data: values must be an object")
	}
	d.Values = obj
	return d, nil
}

// DataOp is one operation of a data write (RFC HR §3.1).
type DataOp struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value,omitempty"`
	// Max is append's bound: the array keeps its newest Max values. Unset
	// is MaxAppend.
	Max *int `json:"max,omitempty"`
}

// ParseDataOps decodes the ops an agent sent, refusing an unknown field and
// a key written twice anywhere in them (strictKeys), as a command is read.
// Applying them (ApplyDataOps) checks the rest.
func ParseDataOps(raw []byte) ([]DataOp, error) {
	if err := strictKeys(raw); err != nil {
		return nil, &DataError{Code: DataCodeInvalidOp, Msg: strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var ops []DataOp
	if err := dec.Decode(&ops); err != nil {
		return nil, dataErrorf(DataCodeInvalidOp, "ops must be an array of {op, path, value?, max?}: %v", err)
	}
	return ops, nil
}

// DataOptions say who writes and against what.
type DataOptions struct {
	// MaxBytes bounds the stored model (its JSON, rev included). Zero is
	// DefaultMaxDataBytes; anything over MaxMaxDataBytes is held to it.
	MaxBytes int
	// BaseRev, when set, must be the model's revision: the write was made
	// against it, and a model that moved on is refused stale_rev.
	BaseRev *int
	// Core is the feed runner's write. Only it may write under FeedsKey.
	Core bool
}

func (o DataOptions) maxBytes() int {
	switch {
	case o.MaxBytes <= 0:
		return DefaultMaxDataBytes
	case o.MaxBytes > MaxMaxDataBytes:
		return MaxMaxDataBytes
	}
	return o.MaxBytes
}

// ApplyDataOps returns the model after ops, its revision one higher. The ops
// apply in order and all or none: cur is never changed, and any refusal
// leaves nothing written. A path that names nothing is a no-op for remove,
// so removing twice is safe.
func ApplyDataOps(cur Data, ops []DataOp, opt DataOptions) (Data, error) {
	if opt.BaseRev != nil && *opt.BaseRev != cur.Rev {
		return Data{}, dataErrorf(DataCodeStaleRev, "base_rev %d is not the data's revision %d: read it again", *opt.BaseRev, cur.Rev)
	}
	if len(ops) == 0 {
		return Data{}, dataErrorf(DataCodeInvalidOp, "a data write needs ops")
	}
	if len(ops) > MaxDataOps {
		return Data{}, dataErrorf(DataCodeInvalidOp, "a data write has %d ops, over %d", len(ops), MaxDataOps)
	}
	values, _ := cloneValue(cur.Values).(map[string]any)
	if values == nil {
		values = map[string]any{}
	}
	for i, op := range ops {
		if err := applyDataOp(values, op, opt.Core); err != nil {
			var de *DataError
			if errors.As(err, &de) {
				return Data{}, &DataError{Code: de.Code, Msg: fmt.Sprintf("op %d: %s", i, de.Msg)}
			}
			return Data{}, err
		}
	}
	next := Data{Rev: cur.Rev + 1, Values: values}
	if err := checkData(next, opt.maxBytes()); err != nil {
		return Data{}, err
	}
	return next, nil
}

// NewData is a model holding values (a JSON object) at revision 1: the
// initial data an open or a render takes. It is checked as a write is, so
// values may not hold FeedsKey.
func NewData(values json.RawMessage, opt DataOptions) (Data, error) {
	v, err := decodeValue(values)
	if err != nil {
		return Data{}, dataErrorf(DataCodeInvalidOp, "data: %v", err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return Data{}, dataErrorf(DataCodeInvalidOp, "data must be a JSON object")
	}
	if _, has := obj[FeedsKey]; has && !opt.Core {
		return Data{}, dataErrorf(DataCodeReservedPath, "/%s is the core's: it keeps the feeds' status there", FeedsKey)
	}
	d := Data{Rev: 1, Values: obj}
	if err := checkData(d, opt.maxBytes()); err != nil {
		return Data{}, err
	}
	return d, nil
}

func checkData(d Data, maxBytes int) error {
	if depthOf(d.Values) > MaxDataDepth {
		return dataErrorf(DataCodeTooDeep, "the data nests deeper than %d levels", MaxDataDepth)
	}
	b, err := json.Marshal(d)
	if err != nil {
		return dataErrorf(DataCodeInvalidOp, "the data does not encode: %v", err)
	}
	if len(b) > maxBytes {
		return dataErrorf(DataCodeTooLarge, "the data would be %d bytes, over %d", len(b), maxBytes)
	}
	return nil
}

func applyDataOp(values map[string]any, op DataOp, core bool) error {
	tokens, err := ParsePointer(op.Path)
	if err != nil {
		return err
	}
	if len(tokens) == 0 {
		return dataErrorf(DataCodeInvalidPointer, "path must name a value under the root, e.g. /weather/temp")
	}
	if tokens[0] == FeedsKey && !core {
		return dataErrorf(DataCodeReservedPath, "/%s is the core's: it keeps the feeds' status there", FeedsKey)
	}
	switch op.Op {
	case DataSet:
		if op.Max != nil {
			return dataErrorf(DataCodeInvalidOp, "set takes no max")
		}
		v, err := opValue(op)
		if err != nil {
			return err
		}
		parent, err := descend(values, tokens[:len(tokens)-1], true)
		if err != nil {
			return err
		}
		return setChild(parent, tokens[len(tokens)-1], v)
	case DataAppend:
		keep := MaxAppend
		if op.Max != nil {
			if *op.Max < 1 || *op.Max > MaxAppend {
				return dataErrorf(DataCodeInvalidOp, "max must be 1 to %d", MaxAppend)
			}
			keep = *op.Max
		}
		v, err := opValue(op)
		if err != nil {
			return err
		}
		parent, err := descend(values, tokens[:len(tokens)-1], true)
		if err != nil {
			return err
		}
		last := tokens[len(tokens)-1]
		cur, found, err := child(parent, last)
		if err != nil {
			return err
		}
		var arr []any
		if found {
			a, ok := cur.([]any)
			if !ok {
				return dataErrorf(DataCodeNotAnArray, "%s holds no array to append to", op.Path)
			}
			arr = a
		}
		arr = append(arr, v)
		if len(arr) > keep {
			arr = append([]any(nil), arr[len(arr)-keep:]...)
		}
		return setChild(parent, last, arr)
	case DataRemove:
		if len(op.Value) > 0 || op.Max != nil {
			return dataErrorf(DataCodeInvalidOp, "remove takes only a path")
		}
		return removeAt(values, tokens)
	}
	return dataErrorf(DataCodeInvalidOp, "op must be set, append or remove")
}

func opValue(op DataOp) (any, error) {
	if len(op.Value) == 0 {
		return nil, dataErrorf(DataCodeInvalidOp, "%s needs a value", op.Op)
	}
	v, err := decodeValue(op.Value)
	if err != nil {
		return nil, dataErrorf(DataCodeInvalidOp, "value: %v", err)
	}
	return v, nil
}

// descend walks tokens from root to the container they name. With create,
// a missing key of an object becomes a new object; without it, a missing
// key or index ends the walk with a nil container and no error, which
// remove reads as nothing to remove.
func descend(root map[string]any, tokens []string, create bool) (any, error) {
	var cur any = root
	for i, tok := range tokens {
		next, found, err := child(cur, tok)
		if err != nil {
			return nil, err
		}
		if !found {
			if !create {
				return nil, nil
			}
			obj, ok := cur.(map[string]any)
			if !ok {
				return nil, dataErrorf(DataCodeNoPath, "%s: no item %q in the array", pointerOf(tokens[:i+1]), tok)
			}
			made := map[string]any{}
			obj[tok] = made
			next = made
		}
		switch next.(type) {
		case map[string]any, []any:
		default:
			return nil, dataErrorf(DataCodeNotAContainer, "%s holds a value, not an object or an array", pointerOf(tokens[:i+1]))
		}
		cur = next
	}
	return cur, nil
}

// child reads tok of container: a key of an object, an index of an array.
func child(container any, tok string) (any, bool, error) {
	switch c := container.(type) {
	case map[string]any:
		v, ok := c[tok]
		return v, ok, nil
	case []any:
		i, err := arrayIndex(tok)
		if err != nil {
			return nil, false, err
		}
		if i >= len(c) {
			return nil, false, nil
		}
		return c[i], true, nil
	}
	return nil, false, dataErrorf(DataCodeNotAContainer, "a value is not an object or an array")
}

func setChild(container any, tok string, v any) error {
	switch c := container.(type) {
	case map[string]any:
		c[tok] = v
		return nil
	case []any:
		i, err := arrayIndex(tok)
		if err != nil {
			return err
		}
		if i >= len(c) {
			return dataErrorf(DataCodeNoPath, "index %d is past the array's end %d: append adds to an array", i, len(c))
		}
		c[i] = v
		return nil
	}
	return dataErrorf(DataCodeNotAContainer, "a value is not an object or an array")
}

// removeAt deletes what tokens name. An array item is removed by giving
// the array's holder a new, shorter array. A path that names nothing is
// left as it is.
func removeAt(root map[string]any, tokens []string) error {
	if len(tokens) == 1 {
		delete(root, tokens[0])
		return nil
	}
	holder, err := descend(root, tokens[:len(tokens)-2], false)
	if err != nil || holder == nil {
		return err
	}
	at := tokens[len(tokens)-2]
	container, found, err := child(holder, at)
	if err != nil || !found {
		return err
	}
	last := tokens[len(tokens)-1]
	switch c := container.(type) {
	case map[string]any:
		delete(c, last)
		return nil
	case []any:
		i, err := arrayIndex(last)
		if err != nil || i >= len(c) {
			return err
		}
		shorter := append(append([]any(nil), c[:i]...), c[i+1:]...)
		return setChild(holder, at, shorter)
	}
	return dataErrorf(DataCodeNotAContainer, "%s holds a value, not an object or an array", pointerOf(tokens[:len(tokens)-1]))
}

// arrayIndex reads an RFC 6901 array index: 0, or digits with no leading
// zero. "-" (past the end) names nothing to read or set; append adds there.
func arrayIndex(tok string) (int, error) {
	if tok == "" || len(tok) > 9 || (len(tok) > 1 && tok[0] == '0') {
		return 0, dataErrorf(DataCodeInvalidPointer, "%q is not an array index", tok)
	}
	for _, r := range tok {
		if r < '0' || r > '9' {
			return 0, dataErrorf(DataCodeInvalidPointer, "%q is not an array index", tok)
		}
	}
	i, _ := strconv.Atoi(tok)
	return i, nil
}

// ParsePointer reads an RFC 6901 JSON Pointer into its reference tokens,
// "~1" read as "/" and "~0" as "~". "" is the whole document (no tokens).
func ParsePointer(p string) ([]string, error) {
	if p == "" {
		return nil, nil
	}
	if len(p) > MaxPointerBytes {
		return nil, dataErrorf(DataCodeInvalidPointer, "a pointer is %d bytes, over %d", len(p), MaxPointerBytes)
	}
	if p[0] != '/' {
		return nil, dataErrorf(DataCodeInvalidPointer, "pointer %q must start with /", p)
	}
	parts := strings.Split(p[1:], "/")
	if len(parts) >= MaxDataDepth {
		return nil, dataErrorf(DataCodeInvalidPointer, "pointer %q has %d steps, over %d", p, len(parts), MaxDataDepth-1)
	}
	for i, part := range parts {
		for j := 0; j < len(part); j++ {
			if part[j] == '~' && (j+1 == len(part) || (part[j+1] != '0' && part[j+1] != '1')) {
				return nil, dataErrorf(DataCodeInvalidPointer, "pointer %q: ~ must be followed by 0 or 1", p)
			}
		}
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
	}
	return parts, nil
}

// Holds reports whether the model has a value at path.
func (d Data) Holds(path string) bool {
	tokens, err := ParsePointer(path)
	if err != nil {
		return false
	}
	var at any = d.Values
	for _, tok := range tokens {
		next, ok, err := child(at, tok)
		if err != nil || !ok {
			return false
		}
		at = next
	}
	return true
}

func pointerOf(tokens []string) string {
	var b strings.Builder
	for _, t := range tokens {
		b.WriteByte('/')
		b.WriteString(strings.ReplaceAll(strings.ReplaceAll(t, "~", "~0"), "/", "~1"))
	}
	return b.String()
}

// decodeValue reads one JSON value as the model keeps it: numbers as
// json.Number, a key written twice refused (as a command's are).
func decodeValue(raw json.RawMessage) (any, error) {
	if err := strictKeys(raw); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func cloneValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		c := make(map[string]any, len(t))
		for k, x := range t {
			c[k] = cloneValue(x)
		}
		return c
	case []any:
		c := make([]any, len(t))
		for i, x := range t {
			c[i] = cloneValue(x)
		}
		return c
	}
	return v
}

// depthOf is how deep v nests: a scalar is 0, an object or array one more
// than its deepest member.
func depthOf(v any) int {
	d := 0
	switch t := v.(type) {
	case map[string]any:
		for _, x := range t {
			d = max(d, depthOf(x))
		}
		return d + 1
	case []any:
		for _, x := range t {
			d = max(d, depthOf(x))
		}
		return d + 1
	}
	return 0
}
