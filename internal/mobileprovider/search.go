package mobileprovider

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"net/url"
)

// searchEntitiesPodcasts is the SAPIK search filter that restricts results
// to podcasts, dropping the episode and personality sections the app shows
// alongside them. The other values the app's filter sheet offers are
// EXPRESSIONS_ARTICLES (episodes) and PERSONALITIES; several can be
// comma-joined.
//
// SAPIK ignores a value it doesn't recognise and answers with every
// section instead of erroring, so this is a narrowing hint, not a
// guarantee - hence the shimmer check in Search below.
const searchEntitiesPodcasts = "CONCEPTS"

// Search looks up shows matching a free-text query.
//
// This goes to SAPIK rather than the v1 mobile API's stations/search: that
// endpoint spends upwards of 10s on queries made of common words ("Pour qui
// travaille France Travail"), past which the gateway gives up and returns a
// cached 503, so a long podcast title would reliably find nothing. SAPIK is
// the backend the app's own search screen uses, answers the same query in
// under 2s, and ranks the exact title first.
//
// SAPIK caps each section at 20 results and offers no pagination, so that
// is the ceiling on what this returns.
func (c *Client) Search(ctx context.Context, query string) ([]SearchResult, error) {
	params := url.Values{
		"entities": {searchEntitiesPodcasts},
		"query":    {query},
	}
	path := "layout/search?" + params.Encode()

	var resp sapikSearchResponse
	if err := c.get(ctx, "search", sapik+path, &resp); err != nil {
		return nil, err
	}

	results := make([]SearchResult, 0, 20)
	seen := make(map[string]bool)
	for _, highlight := range resp.Highlights {
		for _, item := range highlight.Items {
			widget := item.Widget
			action := widget.Action
			// shimmer names the screen the card opens, and is what
			// separates a podcast from an episode or a personality -
			// more reliable than the section heading, and the check
			// that keeps non-podcasts out should the entities filter
			// above stop being honoured. The same podcast can appear
			// in more than one section, so dedupe on the way out.
			if action.Type != "openLayout" || action.Shimmer.ID != "concept" || action.ID == "" {
				continue
			}
			id, err := uuid.Parse(action.ID)
			if err != nil || len(action.ID) != 36 {
				continue
			}
			action.ID = id.String()
			if seen[action.ID] {
				continue
			}
			seen[action.ID] = true

			results = append(results, SearchResult{
				ShowID: action.ID,
				Title:  widget.Titles.text(),
				ImgURL: imageURL(widget.Image.ID),
			})
		}
	}
	return results, nil
}

// sapikSearchResponse is the subset of the SAPIK layout/search response
// this client reads. The full response is a server-driven-UI tree: a list
// of sections ("highlights"), each holding cards, each card carrying the
// action the app would fire when it is tapped. Everything needed here -
// what the card is, what it opens - lives on that action.
type sapikSearchResponse struct {
	Highlights []struct {
		Items []struct {
			Widget struct {
				Image struct {
					// ID is a visual UUID, in the same namespace the v1
					// API uses, so buildImageURL accepts it as-is.
					ID string `json:"id"`
				} `json:"image"`
				Titles sapikTitles `json:"titles"`
				Action struct {
					Type string `json:"type"`
					// ID is the concept (show) UUID for a podcast card -
					// again the same id the v1 API uses.
					ID string `json:"id"`
					// Shimmer names the placeholder screen shown while
					// the target loads, which is how the app tells a
					// podcast ("concept") from an episode ("expression")
					// or a personality.
					Shimmer struct {
						ID string `json:"id"`
					} `json:"shimmer"`
				} `json:"action"`
			} `json:"widget"`
		} `json:"items"`
	} `json:"highlights"`
}

// sapikTitles is a card's title block. SAPIK sends the same text twice:
// once as a plain string, once as a styled object - see sapikText.
type sapikTitles struct {
	Title     string    `json:"title"`
	TitleText sapikText `json:"titleText"`
}

// text returns the card's title, preferring the plain string and falling
// back to the styled variant.
func (t sapikTitles) text() string {
	if t.Title != "" {
		return t.Title
	}
	return t.TitleText.Label
}

// sapikText is a string that SAPIK sends either bare or wrapped in a
// styling object ({"style": ..., "label": ...}), depending on the card and
// the platform segment. Both decode to Label.
type sapikText struct {
	Label string
}

func (t *sapikText) UnmarshalJSON(data []byte) error {
	var bare string
	if err := json.Unmarshal(data, &bare); err == nil {
		t.Label = bare
		return nil
	}
	var wrapped struct {
		Label string `json:"label"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil {
		return err
	}
	t.Label = wrapped.Label
	return nil
}

// SearchResult is a show matched by a search query. Unlike the v1 API's
// search, SAPIK's returns no description or radiofrance.fr page URL for a
// result - only what its card displays - and fetching those would cost one
// extra API call per result.
type SearchResult struct {
	ShowID string
	Title  string
	// ImgURL is "" when the show has no usable cover image.
	ImgURL string
}
