package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const costMigrationFile = "000017_carta_cost_text_and_notes_removal.sql"

// loadGooseUp devolve só o trecho "Up" de uma migration goose.
func loadGooseUp(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "db", "migrations", name))
	if err != nil {
		t.Fatalf("lendo migration: %v", err)
	}
	up := strings.SplitN(string(raw), "-- +goose Down", 2)[0]
	return strings.Replace(up, "-- +goose Up", "", 1)
}

type costMigrationRow struct {
	source string
	tags   []string
	data   string
}

type costMigrationResult struct {
	tags []string
	info map[string]any
	data map[string]any
	raw  string
}

// A migration 000017 deve alinhar o legado ao contrato novo sem esperar o full
// sync: remove as chaves de observação, garante costValueText e converte o custo
// "A combinar" (source_data e tag) para "Pago".
func TestMigration000017_CostTextAndNotesRemoval(t *testing.T) {
	pool := testCatalogPool(t)
	ctx := context.Background()
	up := loadGooseUp(t, costMigrationFile)
	sfx := time.Now().UnixNano()

	rows := map[string]costMigrationRow{
		"a-combinar": {source: "salesforce", tags: []string{"Tema", "Sub", "A combinar", "ORG"},
			data: `{"slug":"a","info":{"cost":"A combinar","costValue":10,"costNotes":"obs","serviceDeadlineNotes":"prazo","isFree":false,"summary":"s"}}`},
		"pago-numerico": {source: "salesforce", tags: []string{"Tema", "Pago"},
			data: `{"info":{"cost":"Pago","costValue":25.5,"costNotes":null,"serviceDeadlineNotes":"prazo"}}`},
		"pago-texto": {source: "salesforce", tags: []string{"Tema", "Pago"},
			data: `{"info":{"cost":"Pago","costValue":null,"costValueText":"Pagamento de DARM","costNotes":"obs"}}`},
		"gratuito-limpo": {source: "salesforce", tags: []string{"Tema", "Gratuito"},
			data: `{"info":{"cost":"Gratuito","costValue":null,"costValueText":null,"isFree":true}}`},
		"sem-info": {source: "salesforce", tags: []string{"Tema", "A combinar"},
			data: `{"slug":"sem-info"}`},
		"json-null": {source: "salesforce", tags: []string{"A combinar"}, data: `null`},
		"outra-fonte": {source: "jobs", tags: []string{"A combinar"},
			data: `{"info":{"cost":"A combinar","costNotes":"obs"}}`},
	}

	run := func(t *testing.T) map[string]costMigrationResult {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(ctx) })

		for name, r := range rows {
			if _, err := tx.Exec(ctx, `
				INSERT INTO catalog_items (external_id, source, type, title, status, tags, source_data)
				VALUES ($1::text, $2::item_source, 'service', $1::text, 'active', $3, $4::jsonb)`,
				fmt.Sprintf("mig17-%s-%d", name, sfx), r.source, r.tags, r.data); err != nil {
				t.Fatalf("insert %s: %v", name, err)
			}
		}
		for i := 0; i < 2; i++ { // 2ª execução: idempotência
			if _, err := tx.Exec(ctx, up); err != nil {
				t.Fatalf("migration (execução %d): %v", i+1, err)
			}
		}

		out := map[string]costMigrationResult{}
		for name := range rows {
			var res costMigrationResult
			var raw []byte
			if err := tx.QueryRow(ctx,
				`SELECT tags, source_data FROM catalog_items WHERE external_id = $1`,
				fmt.Sprintf("mig17-%s-%d", name, sfx),
			).Scan(&res.tags, &raw); err != nil {
				t.Fatalf("select %s: %v", name, err)
			}
			res.raw = string(raw)
			_ = json.Unmarshal(raw, &res.data)
			if res.data != nil {
				res.info, _ = res.data["info"].(map[string]any)
			}
			out[name] = res
		}
		return out
	}
	got := run(t)

	assertNoNotes := func(t *testing.T, info map[string]any) {
		t.Helper()
		for _, k := range []string{"costNotes", "serviceDeadlineNotes"} {
			if _, ok := info[k]; ok {
				t.Errorf("chave %q deveria ter sido removida: %v", k, info)
			}
		}
	}

	t.Run("A combinar vira Pago em source_data e tag", func(t *testing.T) {
		r := got["a-combinar"]
		assertNoNotes(t, r.info)
		if r.info["cost"] != "Pago" || r.info["isFree"] != false {
			t.Errorf("cost/isFree: %v", r.info)
		}
		if v, ok := r.info["costValue"]; !ok || v != nil {
			t.Errorf("costValue deveria ser null: %v", r.info)
		}
		if r.info["costValueText"] != "Pendente Edição - SUBTD" {
			t.Errorf("costValueText: %v", r.info["costValueText"])
		}
		if r.info["summary"] != "s" {
			t.Errorf("campos não relacionados devem ser preservados: %v", r.info)
		}
		if want := []string{"Tema", "Sub", "Pago", "ORG"}; !reflect.DeepEqual(r.tags, want) {
			t.Errorf("tags=%v want %v", r.tags, want)
		}
	})

	t.Run("pago numérico: remove observações e preserva o valor", func(t *testing.T) {
		r := got["pago-numerico"]
		assertNoNotes(t, r.info)
		if r.info["cost"] != "Pago" || r.info["costValue"] != 25.5 {
			t.Errorf("info: %v", r.info)
		}
		if v, ok := r.info["costValueText"]; !ok || v != nil {
			t.Errorf("costValueText deveria existir como null: %v", r.info)
		}
	})

	t.Run("pago em texto livre preserva o texto", func(t *testing.T) {
		r := got["pago-texto"]
		assertNoNotes(t, r.info)
		if r.info["costValueText"] != "Pagamento de DARM" {
			t.Errorf("costValueText: %v", r.info["costValueText"])
		}
	})

	t.Run("gratuito já no formato novo fica intacto", func(t *testing.T) {
		r := got["gratuito-limpo"]
		if r.info["cost"] != "Gratuito" || r.info["isFree"] != true {
			t.Errorf("info: %v", r.info)
		}
		if !reflect.DeepEqual(r.tags, []string{"Tema", "Gratuito"}) {
			t.Errorf("tags=%v", r.tags)
		}
	})

	t.Run("sem info ou JSON null: só a tag muda e nada quebra", func(t *testing.T) {
		if r := got["sem-info"]; r.raw != `{"slug": "sem-info"}` ||
			!reflect.DeepEqual(r.tags, []string{"Tema", "Pago"}) {
			t.Errorf("sem-info: raw=%s tags=%v", r.raw, r.tags)
		}
		if r := got["json-null"]; r.raw != `null` || !reflect.DeepEqual(r.tags, []string{"Pago"}) {
			t.Errorf("json-null: raw=%s tags=%v", r.raw, r.tags)
		}
	})

	t.Run("itens de outras fontes não são tocados", func(t *testing.T) {
		r := got["outra-fonte"]
		if !reflect.DeepEqual(r.tags, []string{"A combinar"}) || r.info["cost"] != "A combinar" {
			t.Errorf("outra-fonte alterada: tags=%v info=%v", r.tags, r.info)
		}
		if r.info["costNotes"] != "obs" {
			t.Errorf("outra-fonte perdeu costNotes: %v", r.info)
		}
	})
}
