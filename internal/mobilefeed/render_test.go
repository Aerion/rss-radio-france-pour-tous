package mobilefeed

import (
	"strings"
	"testing"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
)

func TestRenderUsesSapikJPEGArtwork(t *testing.T) {
	const base = "https://api.radiofrance.fr/sapik/images/"
	const showURL = base + "show-id/568x568"
	const episodeURL = base + "episode-id/1400x1400?quality=80&webp=true#cover"
	items := []item{
		makeItem(mobileprovider.Episode{ImageURL: episodeURL}, "episode"),
		makeItem(mobileprovider.Episode{}, "missing"),
	}
	body, err := render(mobileprovider.Show{ImageURL: showURL}, items, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{showURL + "?webp=false", base + "episode-id/1400x1400?quality=80&amp;webp=false#cover"} {
		if !strings.Contains(body, `<itunes:image href="`+want+`">`) {
			t.Errorf("feed is missing artwork URL %q", want)
		}
	}
	if got := strings.Count(body, "<itunes:image "); got != 2 {
		t.Errorf("feed has %d artwork tags, want 2", got)
	}
}
