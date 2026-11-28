package mobilefeed

import (
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
)

const affairesSensibles = "0b91efaf-26e6-11e4-907f-782bcb6744eb"

var editionSpelling = strings.NewReplacer("’", "'", "ʼ", "'", "é", "e", "–", "-", "—", "-", "‑", "-")
var segmentLabel = regexp.MustCompile(`(^|[-.,:;!?] *)((le )?recit|((l'|les? )?invite([.]?e)?s?)|l'interview|l'entretien) *(:|$)`)
var trailerLabel = regexp.MustCompile(`^(bande[- ]annonce|teaser)( *[-:]|$)|^decouvrez le podcast `)

// Only the main Affaires sensibles subscription drops its standalone segments.
// Unlabelled full editions predate the split format and still appear alongside it.
func excludedEdition(showID string, ep mobileprovider.Episode) bool {
	if showID != affairesSensibles {
		return false
	}
	title := strings.Join(strings.Fields(editionSpelling.Replace(strings.ToLower(ep.Title))), " ")
	if segmentLabel.MatchString(title) || trailerLabel.MatchString(title) {
		return true
	}
	u, err := url.Parse(ep.Link)
	if err != nil {
		return false
	}
	slug := path.Base(u.Path)
	return strings.HasPrefix(slug, "affaires-sensibles-le-recit-du-") ||
		strings.HasPrefix(slug, "affaires-sensibles-l-invite-du-") ||
		strings.HasPrefix(slug, "affaires-sensibles-l-invitee-du-")
}
