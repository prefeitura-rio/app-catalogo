package openapicheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const specHeader = `openapi: "3.1.0"
info: {title: teste, version: "1"}
`

const specBody = specHeader + `
paths:
  /itens/{id}:
    get:
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema: {$ref: "#/components/schemas/Item"}
        "204":
          description: sem corpo
        "401":
          $ref: "#/components/responses/Unauthorized"
        "404":
          $ref: "#/components/responses/Ausente"
        "409":
          $ref: "#/components/responses/Cadeia"
        "429":
          $ref: "#/components/responses/Ciclo"
        "500":
          $ref: "https://exemplo.test/externo.yaml#/Erro"
        "503":
          description: "não é uma resposta com $ref nem objeto"
components:
  responses:
    Unauthorized:
      description: sem token
      content:
        application/json:
          schema: {$ref: "#/components/schemas/Erro"}
    Ausente:
      $ref: "#/components/responses/NaoExiste"
    Ciclo:
      $ref: "#/components/responses/Ciclo"
    Cadeia:
      $ref: "#/components/responses/Unauthorized"
  schemas:
    Erro:
      type: object
      required: [error]
      properties:
        error: {type: string}
    Item:
      type: object
      required: [nome]
      properties:
        nome: {type: string}
        categoria31:
          type: ["string", "null"]
        categoria30:
          type: string
          nullable: true
`

func write(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "openapi.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func open(t *testing.T, content string) *Doc {
	t.Helper()
	return Load(t, write(t, content))
}

func TestOpen_Recusa(t *testing.T) {
	cases := map[string]struct{ path, want string }{
		"arquivo ausente":     {filepath.Join(t.TempDir(), "nao-existe.yaml"), "lendo"},
		"YAML inválido":       {write(t, "openapi: [\n"), "YAML de"},
		"OpenAPI 3.0":         {write(t, "openapi: 3.0.3\npaths: {}\n"), "dialeto 3.1"},
		"sem versão":          {write(t, "paths: {}\n"), "dialeto 3.1"},
		"valor sem JSON":      {write(t, specHeader+"x: .inf\n"), "representável em JSON"},
		"raiz que não é mapa": {write(t, "- a\n- b\n"), "cannot unmarshal"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Open(tc.path); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("erro = %v; queria um erro com %q", err, tc.want)
			}
		})
	}
}

func TestNullableKeywords(t *testing.T) {
	if got := open(t, specBody).NullableKeywords(); len(got) != 1 || got[0] != "/components/schemas/Item/properties/categoria30/nullable" {
		t.Errorf("NullableKeywords = %v", got)
	}
	clean := strings.Replace(specBody, "          nullable: true\n", "", 1)
	if got := open(t, clean).NullableKeywords(); len(got) != 0 {
		t.Errorf("documento sem nullable: %v", got)
	}
	inList := open(t, specHeader+"x:\n  - nullable: true\n")
	if got := inList.NullableKeywords(); len(got) != 1 || got[0] != "/x/0/nullable" {
		t.Errorf("nullable dentro de lista: %v", got)
	}
}

func TestHasResponse(t *testing.T) {
	doc := open(t, specBody)
	for status, want := range map[string]bool{"200": true, "401": true, "404": false, "418": false} {
		if got := doc.HasResponse("GET", "/itens/{id}", status); got != want {
			t.Errorf("HasResponse(%s) = %v, esperado %v", status, got, want)
		}
	}
	if doc.HasResponse("POST", "/itens/{id}", "200") || doc.HasResponse("GET", "/outra", "200") {
		t.Error("operação inexistente não pode declarar resposta")
	}
}

// O ponto do pacote: a 3.1 não tem `nullable`, então o null só entra por `type`.
func TestCheckResponse_NuloSoPorTypeArray(t *testing.T) {
	doc := open(t, specBody)
	cases := map[string]struct {
		body    string
		invalid string
	}{
		"nulo em type [string, null]":   {body: `{"nome":"a","categoria31":null}`},
		"string em type [string, null]": {body: `{"nome":"a","categoria31":"x"}`},
		"campo ausente":                 {body: `{"nome":"a"}`},
		"nulo só com nullable: true":    {body: `{"nome":"a","categoria30":null}`, invalid: "categoria30"},
		"obrigatório ausente":           {body: `{"categoria31":null}`, invalid: "nome"},
		"tipo errado":                   {body: `{"nome":1}`, invalid: "nome"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := doc.CheckResponse("GET", "/itens/{id}", "200", []byte(tc.body))
			switch {
			case tc.invalid == "" && err != nil:
				t.Fatalf("resposta válida recusada: %v", err)
			case tc.invalid != "" && err == nil:
				t.Fatal("resposta inválida aceita")
			case tc.invalid != "" && !strings.Contains(err.Error(), tc.invalid):
				t.Fatalf("o erro não aponta %q: %v", tc.invalid, err)
			}
		})
	}
}

func TestCheckResponse_SegueRefDaResposta(t *testing.T) {
	doc := open(t, specBody)
	if err := doc.CheckResponse("GET", "/itens/{id}", "401", []byte(`{"error":"autenticação necessária"}`)); err != nil {
		t.Fatalf("401 válido: %v", err)
	}
	if err := doc.CheckResponse("GET", "/itens/{id}", "401", []byte(`{"erro":"x"}`)); err == nil {
		t.Fatal("401 sem o campo obrigatório aceito")
	}
	// $ref que aponta para outro $ref.
	if err := doc.CheckResponse("GET", "/itens/{id}", "409", []byte(`{"error":"x"}`)); err != nil {
		t.Fatalf("resposta por cadeia de $ref: %v", err)
	}
}

func TestCheckResponse_ContratoIncompleto(t *testing.T) {
	doc := open(t, specBody)
	cases := map[string]struct{ status, body, want string }{
		"status não declarado":        {"418", `{}`, "não declara a resposta"},
		"$ref que não existe":         {"404", `{}`, "não declara a resposta"},
		"$ref externo":                {"500", `{}`, "não declara a resposta"},
		"resposta sem schema":         {"204", `{}`, "não declara schema"},
		"corpo que não é JSON":        {"200", `<html>`, "não é JSON"},
		"corpo vazio":                 {"200", ``, "não é JSON"},
		"corpo de outro tipo (lista)": {"200", `[]`, "não valida"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := doc.CheckResponse("GET", "/itens/{id}", tc.status, []byte(tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("erro = %v; queria um erro com %q", err, tc.want)
			}
		})
	}
}

func TestCheckResponse_SchemaInvalidoNoYAML(t *testing.T) {
	doc := open(t, strings.Replace(specBody, "required: [error]", "required: erro", 1))
	err := doc.CheckResponse("GET", "/itens/{id}", "401", []byte(`{"error":"x"}`))
	if err == nil || !strings.Contains(err.Error(), "schema inválido") {
		t.Fatalf("erro = %v", err)
	}
}

type recorder struct {
	testing.TB
	errors []string
}

func (r *recorder) Helper() {}

func (r *recorder) Error(args ...any) {
	for _, a := range args {
		if err, ok := a.(error); ok {
			r.errors = append(r.errors, err.Error())
		}
	}
}

func TestValidateResponse_ReprovaOTeste(t *testing.T) {
	doc := open(t, specBody)
	ok, bad := &recorder{TB: t}, &recorder{TB: t}
	doc.ValidateResponse(ok, "GET", "/itens/{id}", "200", []byte(`{"nome":"a"}`))
	doc.ValidateResponse(bad, "GET", "/itens/{id}", "200", []byte(`{"nome":1}`))
	if len(ok.errors) != 0 {
		t.Errorf("resposta válida reprovou o teste: %v", ok.errors)
	}
	if len(bad.errors) != 1 {
		t.Errorf("resposta inválida: %d erro(s), esperado 1", len(bad.errors))
	}
}
