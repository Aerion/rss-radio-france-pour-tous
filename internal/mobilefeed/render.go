package mobilefeed

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/url"

	"github.com/yuin/goldmark"

	"github.com/Aerion/rss-radio-france-pour-tous/internal/mobileprovider"
)

type enclosure struct {
	URL    string `xml:"url,attr"`
	MIME   string `xml:"type,attr"`
	Length int64  `xml:"length,attr"`
}

type link struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
}

type image struct {
	Href string `xml:"href,attr"`
}

func feedImage(href string) *image {
	if href == "" {
		return nil
	}
	u, err := url.Parse(href)
	if err != nil {
		return nil
	}
	query := u.Query()
	query.Set("webp", "false")
	u.RawQuery = query.Encode()
	return &image{Href: u.String()}
}

type guidValue struct {
	Value     string `xml:",chardata"`
	PermaLink string `xml:"isPermaLink,attr,omitempty"`
}
type item struct {
	Title       string    `xml:"title"`
	GUID        guidValue `xml:"guid"`
	Link        string    `xml:"link,omitempty"`
	Description string    `xml:"description"`
	Published   string    `xml:"pubDate"`
	Image       *image    `xml:"itunes:image,omitempty"`
	Duration    string    `xml:"itunes:duration,omitempty"`
	Enclosure   enclosure `xml:"enclosure"`
}

func makeItem(ep mobileprovider.Episode, guid string) item {
	it := item{Title: ep.Title, GUID: guidValue{Value: guid}, Link: ep.Link, Description: ep.Description, Published: ep.Published.UTC().Format(http.TimeFormat),
		Enclosure: enclosure{URL: ep.URL, MIME: ep.MIME, Length: ep.Length}}
	if u, err := url.Parse(guid); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		it.GUID.PermaLink = "false"
	}
	if ep.FirstBroadcastDate != "" {
		it.Description = "*Première diffusion le " + ep.FirstBroadcastDate + ".*\n\n" + it.Description
	}
	var html bytes.Buffer
	if goldmark.Convert([]byte(it.Description), &html) == nil {
		it.Description = html.String()
	}
	if ep.Duration > 0 {
		it.Duration = fmt.Sprintf("%02d:%02d:%02d", ep.Duration/3600, (ep.Duration/60)%60, ep.Duration%60)
	}
	it.Image = feedImage(ep.ImageURL)
	return it
}

type channel struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
	Image       *image `xml:"itunes:image,omitempty"`
	Next        *link  `xml:"atom:link,omitempty"`
	Items       []item `xml:"item"`
}

func render(show mobileprovider.Show, items []item, next string) (string, error) {
	ch := channel{Title: show.Title, Link: show.Link, Description: show.Description, Items: items}
	if next != "" {
		ch.Next = &link{Href: next, Rel: "next"}
	}
	ch.Image = feedImage(show.ImageURL)
	doc := struct {
		XMLName xml.Name `xml:"rss"`
		Version string   `xml:"version,attr"`
		Itunes  string   `xml:"xmlns:itunes,attr"`
		Atom    string   `xml:"xmlns:atom,attr"`
		Channel channel  `xml:"channel"`
	}{Version: "2.0", Itunes: "http://www.itunes.com/dtds/podcast-1.0.dtd", Atom: "http://www.w3.org/2005/Atom", Channel: ch}
	b, err := xml.MarshalIndent(doc, "", "  ")
	return xml.Header + string(b), err
}
