package mobilefeed

import (
	"testing"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
)

func TestAffairesEditions(t *testing.T) {
	for _, tc := range []struct {
		title, slug string
		excluded    bool
	}{
		{"Métropolis - L’intégrale", "", false},
		{"Frédérik Limol, le forcené de Saint-Just", "", false},
		{"« Truffaut-Hitchcock : l’entretien »", "", false},
		{"Le Nouveau Roman. Récit d’une image", "", false},
		{"Destination Z- Le récit", "", true},
		{"Le récit : Marseille", "", true},
		{"Les protocoles de Sion -Récit", "", true},
		{"Les Invité.es : Chloé et Joël", "", true},
		{"Une affaire. L’Invitée : Jeanne", "", true},
		{"Bande-annonce : La justice", "", true},
		{"Titre sans étiquette", "affaires-sensibles-le-recit-du-lundi", true},
	} {
		ep := mobileprovider.Episode{Title: tc.title, Link: "https://www.radiofrance.fr/franceinter/podcasts/affaires-sensibles/" + tc.slug}
		if excludedEdition(affairesSensibles, ep) != tc.excluded || excludedEdition("other", ep) {
			t.Errorf("incorrect edition decision for %q", tc.title)
		}
	}
}
