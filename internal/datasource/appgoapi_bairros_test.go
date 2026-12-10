package datasource

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/prefeitura-rio/app-catalogo/internal/clients"
)

// DEV-1096: o filtro bairro da busca e o cluster_hint das recomendações leem
// catalog_items.bairros. O sync grava nele os bairros distintos de
// locations[].neighborhood do curso, sem valor vazio nem repetido; curso sem
// local (remoto) fica sem bairro.
func TestMapCourse_GravaBairrosDosLocais(t *testing.T) {
	t.Parallel()

	local := func(neighborhood string) clients.CourseLocation {
		return clients.CourseLocation{Neighborhood: neighborhood}
	}
	tests := []struct {
		name      string
		locations []clients.CourseLocation
		want      []string
	}{
		{"um local", []clients.CourseLocation{local("Abolição")}, []string{"Abolição"}},
		{"dois locais em bairros diferentes", []clients.CourseLocation{local("Abolição"), local("Acari")}, []string{"Abolição", "Acari"}},
		{"bairro repetido entre os locais", []clients.CourseLocation{local("Santa Cruz"), local("Santa Cruz")}, []string{"Santa Cruz"}},
		{"bairro repetido com espaços nas pontas", []clients.CourseLocation{local("Santa Cruz"), local("  Santa Cruz ")}, []string{"Santa Cruz"}},
		{"local sem bairro é ignorado", []clients.CourseLocation{local(""), local("Acari"), local("   ")}, []string{"Acari"}},
		{"só locais sem bairro", []clients.CourseLocation{local(""), local("  ")}, []string{}},
		{"sem locais (curso remoto)", nil, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			item := mapCourse(clients.Course{ID: "1", Modalidade: "Presencial", Locations: tt.locations})
			if item.Bairros == nil {
				t.Fatalf("Bairros nil, want %v (slice vazio, como vaga e MEI)", tt.want)
			}
			if !slices.Equal(item.Bairros, tt.want) {
				t.Errorf("Bairros = %q, want %q", item.Bairros, tt.want)
			}
		})
	}
}

func TestMapCourse_SourceDataGuardaOsBairrosDosLocais(t *testing.T) {
	t.Parallel()

	item := mapCourse(clients.Course{
		ID:        "1",
		Locations: []clients.CourseLocation{{Neighborhood: "Abolição"}, {Neighborhood: "Acari"}},
	})

	var data struct {
		Locations []struct {
			Neighborhood string `json:"neighborhood"`
		} `json:"locations"`
	}
	if err := json.Unmarshal(item.SourceData, &data); err != nil {
		t.Fatalf("source_data inválido: %v", err)
	}
	var got []string
	for _, l := range data.Locations {
		got = append(got, l.Neighborhood)
	}
	if want := []string{"Abolição", "Acari"}; !slices.Equal(got, want) {
		t.Errorf("source_data.locations[].neighborhood = %q, want %q", got, want)
	}
}

// O sync regrava os cursos já indexados (upsert por source+external_id), então
// o primeiro sync depois do deploy preenche bairros dos que estavam vazios.
func TestSyncCourses_GravaBairrosNoUpsert(t *testing.T) {
	t.Parallel()

	fetcher := &stubAppGoAPIFetcher{
		courses: []clients.Course{
			{
				ID: "2867", Title: "Presencial em Abolição", Status: "published", IsVisible: true,
				Modalidade: "Presencial",
				Locations:  []clients.CourseLocation{{Neighborhood: "Abolição"}},
			},
			{
				ID: "2865", Title: "Presencial em dois bairros", Status: "published", IsVisible: true,
				Modalidade: "Presencial",
				Locations:  []clients.CourseLocation{{Neighborhood: "Abolição"}, {Neighborhood: "Acari"}},
			},
			{ID: "3000", Title: "Remoto", Status: "published", IsVisible: true, Modalidade: "Remoto"},
		},
	}
	repo := &stubAppGoAPIRepo{}
	ds := NewAppGoAPIDataSource(fetcher, repo, time.Hour)

	if _, _, err := ds.syncCourses(context.Background()); err != nil {
		t.Fatalf("syncCourses: %v", err)
	}

	got := map[string][]string{}
	for _, item := range repo.upserted {
		got[item.ExternalID] = item.Bairros
	}
	want := map[string][]string{
		"2867": {"Abolição"},
		"2865": {"Abolição", "Acari"},
		"3000": {},
	}
	for id, bairros := range want {
		if !slices.Equal(got[id], bairros) {
			t.Errorf("curso %s: bairros = %q, want %q", id, got[id], bairros)
		}
	}
}
