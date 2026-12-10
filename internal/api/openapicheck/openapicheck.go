// Package openapicheck lê o openapi.yaml como o OpenAPI 3.1 que ele declara
// (schemas em JSON Schema 2020-12) e valida respostas reais contra ele.
//
// Só os testes importam este pacote. O kin-openapi, que os outros testes usam,
// aplica ao `nullable` a regra do OpenAPI 3.0 e por isso aceita um contrato que
// um cliente 3.1 recusa; aqui o `nullable` não existe, como na 3.1.
package openapicheck

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

const resource = "openapi.json"

// Doc é o openapi.yaml carregado para validação.
type Doc struct {
	tree     map[string]any
	compiler *jsonschema.Compiler
}

// Load lê o YAML em path. Falha o teste se o arquivo não declara OpenAPI 3.1,
// porque a validação por JSON Schema 2020-12 só vale para esse dialeto.
func Load(t testing.TB, path string) *Doc {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("lendo %s: %v", path, err)
	}
	var parsed any
	if err := yaml.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("YAML de %s: %v", path, err)
	}
	asJSON, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("%s não é representável em JSON: %v", path, err)
	}
	var tree map[string]any
	if err := json.Unmarshal(asJSON, &tree); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if version, _ := tree["openapi"].(string); !strings.HasPrefix(version, "3.1") {
		t.Fatalf("%s declara openapi %q: este teste valida o dialeto 3.1", path, version)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(asJSON))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	if err := compiler.AddResource(resource, doc); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return &Doc{tree: tree, compiler: compiler}
}

// NullableKeywords lista onde o documento usa `nullable`, palavra do OpenAPI
// 3.0 que não existe na 3.1 (lá, o nulo entra em `type: ["string", "null"]`).
func (d *Doc) NullableKeywords() []string {
	var found []string
	var walk func(node any, pointer string)
	walk = func(node any, pointer string) {
		switch v := node.(type) {
		case map[string]any:
			for key, child := range v {
				if key == "nullable" {
					found = append(found, pointer+"/"+key)
				}
				walk(child, pointer+"/"+escapePointer(key))
			}
		case []any:
			for i, child := range v {
				walk(child, fmt.Sprintf("%s/%d", pointer, i))
			}
		}
	}
	walk(d.tree, "")
	sort.Strings(found)
	return found
}

// HasResponse diz se a operação declara a resposta com esse status.
func (d *Doc) HasResponse(method, route, status string) bool {
	_, ok := d.operationResponse(method, route, status)
	return ok
}

// ValidateResponse valida o corpo JSON contra o schema que a operação declara
// para o status, seguindo os $ref de components/responses.
func (d *Doc) ValidateResponse(t testing.TB, method, route, status string, body []byte) {
	t.Helper()
	pointer, ok := d.operationResponse(method, route, status)
	if !ok {
		t.Errorf("%s %s: o openapi.yaml não declara a resposta %s", method, route, status)
		return
	}
	schemaPointer := pointer + "/content/application~1json/schema"
	if _, ok := lookup(d.tree, schemaPointer); !ok {
		t.Errorf("%s %s: a resposta %s não declara schema application/json", method, route, status)
		return
	}
	schema, err := d.compiler.Compile(resource + "#" + escapeFragment(schemaPointer))
	if err != nil {
		t.Errorf("%s %s %s: schema inválido no openapi.yaml: %v", method, route, status, err)
		return
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		t.Errorf("%s %s %s: corpo não é JSON: %v\n%s", method, route, status, err, body)
		return
	}
	if err := schema.Validate(instance); err != nil {
		t.Errorf("%s %s %s: a resposta real não valida contra o openapi.yaml (3.1):\n%v\ncorpo: %s", method, route, status, err, body)
	}
}

// operationResponse devolve o ponteiro JSON do objeto da resposta, depois de
// seguir um $ref para components/responses.
func (d *Doc) operationResponse(method, route, status string) (string, bool) {
	pointer := "/paths/" + escapePointer(route) + "/" + strings.ToLower(method) + "/responses/" + escapePointer(status)
	node, ok := lookup(d.tree, pointer)
	if !ok {
		return "", false
	}
	if obj, isMap := node.(map[string]any); isMap {
		if ref, isRef := obj["$ref"].(string); isRef {
			target := strings.TrimPrefix(ref, "#")
			if _, found := lookup(d.tree, target); !found || target == ref {
				return "", false
			}
			return target, true
		}
	}
	return pointer, true
}

func lookup(tree any, pointer string) (any, bool) {
	node := tree
	for _, segment := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
		segment = strings.NewReplacer("~1", "/", "~0", "~").Replace(segment)
		obj, ok := node.(map[string]any)
		if !ok {
			return nil, false
		}
		if node, ok = obj[segment]; !ok {
			return nil, false
		}
	}
	return node, true
}

func escapePointer(segment string) string {
	return strings.NewReplacer("~", "~0", "/", "~1").Replace(segment)
}

// escapeFragment codifica o ponteiro como fragmento de URL (`{id}` vira `%7Bid%7D`).
func escapeFragment(pointer string) string {
	segments := strings.Split(pointer, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}
