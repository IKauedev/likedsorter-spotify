package download

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"time"
)

var ErrNoJamendoKey = errors.New("JAMENDO_CLIENT_ID não configurado")

type Jamendo struct {
	f        *fetcher
	clientID string
	dlFormat string
	ext      string
}

func NewJamendo(o Options) (*Jamendo, error) {
	if o.ClientID == "" {
		return nil, ErrNoJamendoKey
	}
	f, err := newFetcher(o, "https://api.jamendo.com/v3.0", "jamendo.com")
	if err != nil {
		return nil, err
	}
	j := &Jamendo{f: f, clientID: o.ClientID, dlFormat: "mp32", ext: ".mp3"}
	switch o.Format {
	case FormatFLAC:
		j.dlFormat, j.ext = "flac", ".flac"
	case FormatOGG:
		j.dlFormat, j.ext = "ogg", ".ogg"
	}
	return j, nil
}

func (j *Jamendo) Name() string { return SourceJamendo }

type jamendoAlbum struct {
	ID      flex   `json:"id"`
	Name    string `json:"name"`
	Release string `json:"releasedate"`
	Artist  string `json:"artist_name"`
	Tracks  []struct {
		Position flex   `json:"position"`
		Name     string `json:"name"`
		Duration flex   `json:"duration"`
		License  string `json:"license_ccurl"`
		URL      string `json:"audiodownload"`
		Allowed  bool   `json:"audiodownload_allowed"`
	} `json:"tracks"`
}

func (j *Jamendo) get(ctx context.Context, method string, v url.Values, results any) error {
	v.Set("client_id", j.clientID)
	v.Set("format", "json")
	raw := struct {
		Headers struct {
			Status  string `json:"status"`
			Code    int    `json:"code"`
			Message string `json:"error_message"`
		} `json:"headers"`
		Results any `json:"results"`
	}{Results: results}
	if err := j.f.json(ctx, j.f.base.String()+method+"?"+v.Encode(), &raw); err != nil {
		return fmt.Errorf("jamendo: %w", err)
	}
	if raw.Headers.Status != "success" {
		return fmt.Errorf("jamendo: %s (código %d)", raw.Headers.Message, raw.Headers.Code)
	}
	return nil
}

func (j *Jamendo) albums(ctx context.Context, v url.Values) ([]Album, error) {
	v.Set("audiodlformat", j.dlFormat)
	var raw []jamendoAlbum
	if err := j.get(ctx, "/albums/tracks/", v, &raw); err != nil {
		return nil, err
	}
	out := make([]Album, 0, len(raw))
	for _, r := range raw {
		a := Album{Source: SourceJamendo, ID: r.ID.first(), Title: r.Name, Artist: r.Artist, Year: yearOf(r.Release),
			Page: "https://www.jamendo.com/album/" + r.ID.first()}
		for _, t := range r.Tracks {
			if !t.Allowed || t.URL == "" {
				a.Blocked++
				continue
			}
			secs, _ := strconv.Atoi(t.Duration.first())
			a.Tracks = append(a.Tracks, Track{Number: leadingInt(t.Position.first()), Title: t.Name, Artist: r.Artist,
				Duration: time.Duration(secs) * time.Second, License: t.License, Ext: j.ext, URL: t.URL})
			a.License = t.License
		}
		sort.SliceStable(a.Tracks, func(x, y int) bool { return a.Tracks[x].Number < a.Tracks[y].Number })
		out = append(out, a)
	}
	return out, nil
}

func (j *Jamendo) Search(ctx context.Context, text string, limit int) ([]Album, error) {
	var raw []struct {
		AlbumID flex   `json:"album_id"`
		Album   string `json:"album_name"`
		Artist  string `json:"artist_name"`
		Release string `json:"releasedate"`
		License string `json:"license_ccurl"`
	}
	v := url.Values{"search": {text}, "groupby": {"album_id"}, "limit": {strconv.Itoa(limit)}}
	if err := j.get(ctx, "/tracks/", v, &raw); err != nil {
		return nil, err
	}
	var out []Album
	for _, r := range raw {
		if id := r.AlbumID.first(); jamendoIDRe.MatchString(id) {
			out = append(out, Album{Source: SourceJamendo, ID: id, Title: r.Album, Artist: r.Artist, Year: yearOf(r.Release),
				License: r.License, Page: "https://www.jamendo.com/album/" + id})
		}
	}
	return out, nil
}

func (j *Jamendo) Album(ctx context.Context, id string) (*Album, error) {
	if !jamendoIDRe.MatchString(id) {
		return nil, fmt.Errorf("jamendo: identificador inválido %q", id)
	}
	as, err := j.albums(ctx, url.Values{"id": {id}})
	if err != nil {
		return nil, err
	}
	if len(as) == 0 {
		return nil, fmt.Errorf("jamendo: o álbum %s não existe", id)
	}
	if len(as[0].Tracks) == 0 {
		return nil, fmt.Errorf("%w: o artista não liberou as faixas de %s", ErrNotAllowed, as[0].Page)
	}
	return &as[0], nil
}

func (j *Jamendo) ArtistAlbums(ctx context.Context, artist string, limit int) ([]Album, error) {
	as, err := j.albums(ctx, url.Values{"artist_name": {artist}, "limit": {strconv.Itoa(limit)}})
	if err != nil {
		return nil, err
	}
	var out []Album
	for i := range as {
		if keepArtist(&as[i], artist) {
			out = append(out, as[i])
		}
	}
	return out, nil
}

func (j *Jamendo) Fetch(ctx context.Context, t Track, dst *os.File) error {
	return j.f.file(ctx, t, dst)
}
