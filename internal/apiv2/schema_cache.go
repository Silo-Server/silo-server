package apiv2

import (
	"encoding"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
)

const schemaRefPrefix = "#/components/schemas/"

var errReadOnlySchemaRegistry = errors.New("apiv2: runtimeSchemaRegistry is read-only; use GenerateOpenAPI() or humaConfig()")

var (
	timeType            = reflect.TypeFor[time.Time]()
	schemaProviderType  = reflect.TypeFor[huma.SchemaProvider]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// baseSchemaSnapshot holds the read-only component schemas and declared
// operations produced once by registerAll. Runtime listeners without
// testRegister reuse these schemas through runtimeSchemaRegistry instead of
// running Huma's reflection and message precomputation on every NewHandler
// call.
//
// schemas lists every component by name. Only those a request is validated
// against have a value (requestSchemas); one that only responses use is nil,
// because the document that shows it is the committed artifact and nothing
// validates a response.
type baseSchemaSnapshot struct {
	schemas  map[string]*huma.Schema
	types    map[string]reflect.Type
	declared []Declared
}

var sharedRuntimeSchemas = sync.OnceValue(func() *baseSchemaSnapshot {
	api := huma.NewAPI(humaConfig(), noopAdapter{})
	reg := &Registry{api: api}
	registerAll(reg)

	src := api.OpenAPI().Components.Schemas
	srcMap := src.Map()
	snap := &baseSchemaSnapshot{
		schemas:  make(map[string]*huma.Schema, len(srcMap)),
		types:    make(map[string]reflect.Type, len(srcMap)),
		declared: reg.Declared(),
	}
	requests := requestSchemas(api.OpenAPI())
	for name := range srcMap {
		snap.schemas[name] = requests[name]
		if typ := src.TypeFromRef(schemaRefPrefix + name); typ != nil {
			snap.types[name] = typ
		}
	}
	return snap
})

// requestSchemas returns the components reachable from any operation's
// parameters or request body: all that Huma validates.
func requestSchemas(oapi *huma.OpenAPI) map[string]*huma.Schema {
	found := map[string]*huma.Schema{}
	var visit func(s *huma.Schema)
	visit = func(s *huma.Schema) {
		if s == nil {
			return
		}
		if name, ok := strings.CutPrefix(s.Ref, schemaRefPrefix); ok && found[name] == nil {
			found[name] = oapi.Components.Schemas.SchemaFromRef(s.Ref)
			visit(found[name])
		}
		visit(s.Items)
		visit(s.Not)
		if extra, ok := s.AdditionalProperties.(*huma.Schema); ok {
			visit(extra)
		}
		for _, property := range s.Properties {
			visit(property)
		}
		for _, options := range [][]*huma.Schema{s.OneOf, s.AnyOf, s.AllOf} {
			for _, option := range options {
				visit(option)
			}
		}
	}
	eachOperation(oapi, func(op *huma.Operation) {
		for _, param := range op.Parameters {
			visit(param.Schema)
		}
		if op.RequestBody != nil {
			for _, media := range op.RequestBody.Content {
				visit(media.Schema)
			}
		}
	})
	return found
}

func eachOperation(oapi *huma.OpenAPI, fn func(*huma.Operation)) {
	for _, item := range oapi.Paths {
		for _, op := range []*huma.Operation{item.Get, item.Put, item.Post, item.Delete, item.Options, item.Head, item.Patch, item.Trace} {
			if op != nil {
				fn(op)
			}
		}
	}
}

// releaseDocs drops the documentation Huma keeps with every registered
// operation and no request reads. A listener serves the committed document. A
// request reads its operation's query parameters (queryParams; Huma validates
// parameters from its own copy), whether the success is a gzip export
// (normalizeAccept) and the metadata that is set, so only those stay.
func releaseDocs(oapi *huma.OpenAPI) {
	eachOperation(oapi, func(op *huma.Operation) {
		var query []*huma.Param
		for _, param := range op.Parameters {
			if param.In == paramInQuery {
				query = append(query, param)
			}
		}
		op.Parameters = query
		if succeedsWithGzip(op) {
			op.Responses = map[string]*huma.Response{"200": op.Responses["200"]}
		} else {
			op.Responses = nil
		}
		op.Errors, op.Extensions, op.Security = nil, nil, nil
		op.Metadata = setMetadata(op.Metadata)
	})
	oapi.Paths = nil
}

// setMetadata copies the entries of an operation's metadata that hold a value.
// Most are false or empty, which a reader sees for a missing key too.
func setMetadata(metadata map[string]any) map[string]any {
	set := map[string]any{}
	for key, value := range metadata {
		if !reflect.ValueOf(value).IsZero() {
			set[key] = value
		}
	}
	return set
}

// runtimeSchemaRegistry is a read-only huma.Registry backed by
// baseSchemaSnapshot. Production and standard test routers (deps.testRegister
// == nil) use it to resolve base struct types to $ref without re-running Huma
// reflection or message precomputation; callers that mutate or extend schemas
// (GenerateOpenAPI, testRegister) use humaConfig() instead, unless a test only
// adds probe types and opts into probeSchemaRegistry.
type runtimeSchemaRegistry struct {
	base      *baseSchemaSnapshot
	seenForms map[string]bool
	aliases   map[reflect.Type]reflect.Type
}

var _ huma.Registry = (*runtimeSchemaRegistry)(nil)

func newRuntimeSchemaRegistry() *runtimeSchemaRegistry {
	return &runtimeSchemaRegistry{base: sharedRuntimeSchemas()}
}

func runtimeHumaConfig() huma.Config {
	cfg := humaConfig()
	cfg.Components.Schemas = newRuntimeSchemaRegistry()
	return cfg
}

func (r *runtimeSchemaRegistry) claimBaseFormSchema(name string) bool {
	if _, ok := r.base.schemas[name]; !ok {
		return false
	}
	if _, isStruct := r.base.types[name]; isStruct {
		return false
	}
	if r.seenForms == nil {
		r.seenForms = make(map[string]bool)
	}
	if r.seenForms[name] {
		return false
	}
	r.seenForms[name] = true
	return true
}

func derefType(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t
}

func schemaGetsRef(t reflect.Type) bool {
	if t.Kind() != reflect.Struct || t == timeType {
		return false
	}
	ptrT := reflect.PointerTo(t)
	if t.Implements(schemaProviderType) || ptrT.Implements(schemaProviderType) {
		return false
	}
	if t.Implements(textUnmarshalerType) || ptrT.Implements(textUnmarshalerType) {
		return false
	}
	return true
}

func (r *runtimeSchemaRegistry) Schema(t reflect.Type, allowRef bool, hint string) *huma.Schema {
	origType := t
	t = derefType(t)
	if t.Kind() == reflect.Array || t.Kind() == reflect.Slice {
		origType = t
	}
	if alias, ok := r.aliases[t]; ok {
		return r.Schema(alias, allowRef, hint)
	}
	if !schemaGetsRef(t) {
		return huma.SchemaFromType(r, origType)
	}

	name := nativeSchemaName(origType, hint)
	if _, ok := r.base.schemas[name]; !ok {
		panic(fmt.Errorf("apiv2: runtimeSchemaRegistry cannot register new schema %s (%s); use humaConfig()", name, t))
	}
	if r.base.types[name] != t {
		panic(fmt.Errorf("duplicate name: %s, new type: %s, existing type: %s", name, t, r.base.types[name]))
	}
	if !allowRef {
		panic(fmt.Errorf("apiv2: runtimeSchemaRegistry is read-only and does not support inline (allowRef=false) lookup of %s; use humaConfig()", name))
	}
	return &huma.Schema{Ref: schemaRefPrefix + name}
}

func (r *runtimeSchemaRegistry) SchemaFromRef(ref string) *huma.Schema {
	name, ok := strings.CutPrefix(ref, schemaRefPrefix)
	if !ok {
		return nil
	}
	return r.base.schemas[name]
}

func (r *runtimeSchemaRegistry) TypeFromRef(ref string) reflect.Type {
	name, ok := strings.CutPrefix(ref, schemaRefPrefix)
	if !ok {
		return nil
	}
	return r.base.types[name]
}

func (r *runtimeSchemaRegistry) Map() map[string]*huma.Schema {
	panic("apiv2: runtimeSchemaRegistry is read-only; use humaConfig() to inspect or mutate the schema map")
}

func (r *runtimeSchemaRegistry) RegisterTypeAlias(t reflect.Type, alias reflect.Type) {
	if r.aliases == nil {
		r.aliases = make(map[reflect.Type]reflect.Type)
	}
	r.aliases[t] = alias
}

func (r *runtimeSchemaRegistry) MarshalJSON() ([]byte, error) {
	return nil, errReadOnlySchemaRegistry
}

func (r *runtimeSchemaRegistry) MarshalYAML() (any, error) {
	return nil, errReadOnlySchemaRegistry
}

// probeSchemaRegistry resolves base types read-only from the shared snapshot,
// as runtimeSchemaRegistry does, and builds any other type, such as a test
// probe's, in a registry of its own.
type probeSchemaRegistry struct {
	*runtimeSchemaRegistry
	probes huma.Registry
}

func probeHumaConfig() huma.Config {
	cfg := humaConfig()
	cfg.Components.Schemas = &probeSchemaRegistry{
		runtimeSchemaRegistry: newRuntimeSchemaRegistry(),
		probes:                huma.NewMapRegistry(schemaRefPrefix, nativeSchemaName),
	}
	return cfg
}

func (r *probeSchemaRegistry) Schema(t reflect.Type, allowRef bool, hint string) *huma.Schema {
	origType := t
	t = derefType(t)
	if t.Kind() == reflect.Array || t.Kind() == reflect.Slice {
		origType = t
	}
	if alias, ok := r.aliases[t]; ok {
		return r.Schema(alias, allowRef, hint)
	}
	if !schemaGetsRef(t) {
		// Recurse through this registry, so a probe type inside a slice or
		// map is built here rather than refused by the snapshot.
		return huma.SchemaFromType(r, origType)
	}
	if _, ok := r.base.schemas[nativeSchemaName(origType, hint)]; ok {
		return r.runtimeSchemaRegistry.Schema(origType, allowRef, hint)
	}
	return r.probes.Schema(origType, allowRef, hint)
}

func (r *probeSchemaRegistry) SchemaFromRef(ref string) *huma.Schema {
	if s := r.runtimeSchemaRegistry.SchemaFromRef(ref); s != nil {
		return s
	}
	return r.probes.SchemaFromRef(ref)
}

func (r *probeSchemaRegistry) TypeFromRef(ref string) reflect.Type {
	if t := r.runtimeSchemaRegistry.TypeFromRef(ref); t != nil {
		return t
	}
	return r.probes.TypeFromRef(ref)
}

// Map holds only the schemas built for probes; the base schemas stay
// read-only.
func (r *probeSchemaRegistry) Map() map[string]*huma.Schema {
	return r.probes.Map()
}

func (r *probeSchemaRegistry) RegisterTypeAlias(t reflect.Type, alias reflect.Type) {
	r.runtimeSchemaRegistry.RegisterTypeAlias(t, alias)
	r.probes.RegisterTypeAlias(t, alias)
}
