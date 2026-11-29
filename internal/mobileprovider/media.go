package mobileprovider

import (
	"context"
	"errors"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

// Transistor advertises partner-hosted recordings as well as Radio France files.
// Podcast clients fetch these URLs directly.
func mediaURL(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.User == nil && u.Hostname() != "" && u.Port() == "" && !strings.HasSuffix(u.Host, ":")
}

// Only Radio France CDN filenames can identify an existing Radio France wrapper.
func radioFranceMediaHost(host string) bool {
	host = strings.ToLower(host)
	for _, domain := range []string{"radiofrance-podcast.net", "radiofrance.fr", "radiofrance-podcast.fr"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

type metadata struct {
	ID, Title, SquareImageID, ShareText string
	ReleaseDate                         time.Time
	Duration                            int64
}
type preferredURLKey struct{}

// WithPreferredURL allows a previously published or verified source to keep
// its place when Transistor returns multiple encodings of the same audio.
func WithPreferredURL(ctx context.Context, raw string) context.Context {
	return context.WithValue(ctx, preferredURLKey{}, raw)
}

type source struct {
	URL    string
	Preset struct{ Encoding string }
}
type sources struct{ Sources []source }

// The download API also wraps the same CDN object in a public proxycast
// redirect. Retain a published wrapper while its exact object name still
// occurs in the AOD list. Its filename retains the container extension.
func preferPublicURL(variants []source, preferred string) []source {
	if preferred == "" {
		return variants
	}
	original, err := url.Parse(preferred)
	if err != nil || !mediaURL(original) {
		return variants
	}
	for i, v := range variants {
		if v.URL == preferred {
			copy(variants[1:i+1], variants[:i])
			variants[0] = v
			return variants
		}
	}
	if original.Host != "proxycast.radiofrance.fr" || original.RawQuery != "" {
		return variants
	}
	for _, v := range variants {
		u, err := url.Parse(v.URL)
		if err == nil && mediaURL(u) && radioFranceMediaHost(u.Hostname()) && path.Base(original.Path) == path.Base(u.Path) {
			return append([]source{{URL: preferred}}, variants...)
		}
	}
	return variants
}
func (c *Client) audio(ctx context.Context, id, endpoint string) ([]source, error) {
	var s sources
	err := c.get(ctx, endpoint, transistor+endpoint+"/"+id, &s)
	if unavailable(err) {
		return nil, nil
	}
	if err == nil && s.Sources == nil {
		return nil, c.bad(ctx, id, "invalid Transistor sources")
	}
	return s.Sources, err
}
func (c *Client) Episode(ctx context.Context, id string) (Episode, error) {
	return c.LookupEpisode(ctx, id, Episode{}, false)
}

// LookupEpisode reuses known released metadata while audio is still missing.
// Recovered recordings must pass current metadata validation before publication.
func (c *Client) LookupEpisode(ctx context.Context, id string, previous Episode, deferDescription bool) (Episode, error) {
	e := Episode{ID: id}
	if !validID(id) {
		return e, errors.New("invalid expression ID")
	}
	if previous.URL != "" && !previous.DescriptionRetryAt.IsZero() {
		return c.describe(ctx, previous), nil
	}
	knownMissing := previous.ID == id && previous.URL == "" && previous.Title != "" && !previous.Published.IsZero() && !previous.Published.After(time.Now())
	if knownMissing {
		audio, err := c.recording(ctx, id)
		if err == nil && audio.URL == "" {
			c.event(ctx, id, "editorial_skipped_unplayable")
			c.event(ctx, id, "metadata_skipped_still_missing")
		}
		if err != nil || audio.URL == "" {
			return previous, err
		}
		e.URL, e.MIME = audio.URL, audio.MIME
	}
	var m metadata
	if err := c.get(ctx, "metadata", sapik+"expression/"+id, &m); err != nil {
		if unavailable(err) {
			return Episode{ID: id}, nil
		}
		return e, err
	}
	if m.ID != id || m.ReleaseDate.IsZero() || strings.TrimSpace(m.Title) == "" {
		return e, c.bad(ctx, id, "incomplete expression metadata")
	}
	e.Published = m.ReleaseDate
	e.Duration = m.Duration
	e.Title = m.Title
	e.Link = publicLink(m.ShareText)
	e.ImageURL = imageURL(m.SquareImageID)
	if e.Published.After(time.Now()) {
		e.URL, e.MIME = "", ""
		return e, nil
	}

	if !knownMissing {
		audio, err := c.recording(ctx, id)
		if err == nil && audio.URL == "" {
			c.event(ctx, id, "editorial_skipped_unplayable")
		}
		if err != nil || audio.URL == "" {
			return e, err
		}
		e.URL, e.MIME = audio.URL, audio.MIME
	}
	if deferDescription {
		e.DescriptionRetryAt = time.Now().Add(time.Minute)
		return e, nil
	}
	return c.describe(ctx, e), nil
}

// The app labels reruns in French in the episode header. A single display
// date may differ from the release date and does not identify a first airing.
var firstBroadcast = regexp.MustCompile(`(?i)(?:^|•) *première diffusion le +(?:(?:lundi|mardi|mercredi|jeudi|vendredi|samedi|dimanche) +)?((?:1er|[0-3]?[0-9]) +(?:janvier|février|mars|avril|mai|juin|juillet|août|septembre|octobre|novembre|décembre) +[0-9]{4})$`)

func firstBroadcastDate(subtitle string) string {
	subtitle = strings.Join(strings.Fields(subtitle), " ")
	if match := firstBroadcast.FindStringSubmatch(subtitle); match != nil {
		return strings.ToLower(match[1])
	}
	return ""
}

func (c *Client) describe(ctx context.Context, e Episode) Episode {
	var l layout
	err := c.get(ctx, "editorial", sapik+"layout/"+e.ID, &l)
	if err == nil {
		if l.ID != e.ID || l.Highlights == nil {
			err = c.bad(ctx, e.ID, "invalid expression layout")
		} else {
			e.Description = editorial(l)
			e.FirstBroadcastDate = firstBroadcastDate(l.Header.Bottom.Titles.Subtitle)
		}
	}
	e.DescriptionRetryAt = time.Time{}
	if err != nil && !unavailable(err) {
		e.DescriptionRetryAt = time.Now().Add(time.Hour)
	}
	return e
}

func (c *Client) recording(ctx context.Context, id string) (Episode, error) {
	e := Episode{ID: id}
	// Some playable archives have compact metadata and audio, but no editorial page.
	// The player advertises the direct file. Avoid a CDN round trip for each entry.
	for _, endpoint := range []string{"aod", "download"} {
		variants, err := c.audio(ctx, id, endpoint)
		if err != nil {
			return e, err
		}
		preferred, _ := ctx.Value(preferredURLKey{}).(string)
		for _, variant := range preferPublicURL(variants, preferred) {
			u, err := url.Parse(variant.URL)
			if err != nil || !mediaURL(u) {
				continue
			}
			typ := audioType(u.Path, variant.Preset.Encoding)
			if typ != "" {
				e.URL, e.MIME = variant.URL, typ
				return e, nil
			}
		}
	}
	return e, nil
}

func audioType(file, encoding string) string {
	switch strings.ToLower(path.Ext(file)) {
	case ".m4a", ".mp4":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
	case ".aac":
		return "audio/aac"
	}
	switch strings.ToUpper(encoding) {
	case "AAC":
		return "audio/mp4" // Transistor packages its AAC podcast presets in M4A.
	case "MP3":
		return "audio/mpeg"
	}
	return ""
}
