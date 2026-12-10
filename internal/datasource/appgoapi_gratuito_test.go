package datasource

import (
	"encoding/json"
	"testing"

	"github.com/prefeitura-rio/app-catalogo/internal/clients"
)

// DEV-1095: o filtro gratuito da busca lê source_data->>'gratuito'. O sync grava
// no source_data o que o app-go-api informa do curso: true e false são gravados
// como boolean, e a resposta sem o campo fica null (desconhecido), nunca false.
func TestMapCourse_GravaGratuitoNoSourceData(t *testing.T) {
	t.Parallel()

	gratuito, pago := true, false
	tests := []struct {
		name     string
		gratuito *bool
		want     string
	}{
		{"gratuito", &gratuito, "true"},
		{"pago", &pago, "false"},
		{"fonte sem o campo", nil, "null"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			item := mapCourse(clients.Course{ID: "1", Gratuito: tt.gratuito})

			var data map[string]json.RawMessage
			if err := json.Unmarshal(item.SourceData, &data); err != nil {
				t.Fatalf("source_data inválido: %v", err)
			}
			got, ok := data["gratuito"]
			if !ok {
				t.Fatalf("source_data sem a chave gratuito: %s", item.SourceData)
			}
			if string(got) != tt.want {
				t.Errorf("source_data.gratuito = %s, want %s", got, tt.want)
			}
		})
	}
}
