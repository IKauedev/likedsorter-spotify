package download

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type Archive struct {
	f      *fetcher
	format string
}

func NewArchive(o Options) (*Archive, error) {
	f, err := newFetcher(o, "https://archive.org", "archive.org")
	if err != nil {
		return nil, err
	}
	return &Archive{f: f, format: o.Format}, nil
}

func (a *Archive) Name() string { return SourceArchive }

const archiveFilter = `mediatype:audio AND collection:netlabels AND licenseurl:*creativecommons.org* AND (format:MP3 OR format:FLAC OR format:Ogg)`

func (a *Archive) query(ctx context.Context, q string, limit int) ([]Album, error) {
	v := url.Values{
		"q": {archiveFilter + " AND " + q}, "fl[]": {"identifier", "title", "creator", "date", "licenseurl"},
		"sort[]": {"downloads desc"}, "rows": {strconv.Itoa(limit)}, "output": {"json"},
	}
	var raw struct {
		Response struct {
			Docs []struct {
				ID      string `json:"identifier"`
				Title   flex   `json:"title"`
				Creator flex   `json:"creator"`
				Date    flex   `json:"date"`
				License flex   `json:"licenseurl"`
			} `json:"docs"`
		} `json:"response"`
	}
	if err := a.f.json(ctx, a.f.base.String()+"/advancedsearch.php?"+v.Encode(), &raw); err != nil {
		return nil, fmt.Errorf("internet archive: %w", err)
	}
	out := make([]Album, 0, len(raw.Response.Docs))
	for _, d := range raw.Response.Docs {
		if !archiveIDRe.MatchString(d.ID) || !OpenLicense(d.License.first()) {
			continue
		}
		out = append(out, Album{Source: SourceArchive, ID: d.ID, Title: albumName(d.Title.first(), d.Creator), Artist: strings.Join(d.Creator, ", "),
			Year: yearOf(d.Date.first()), License: d.License.first(), Page: a.page(d.ID)})
	}
	return out, nil
}

func albumName(title string, creators []string) string {
	for _, c := range creators {
		for _, sep := range []string{" - ", " – ", ": "} {
			if n := len(c) + len(sep); c != "" && len(title) > n && strings.EqualFold(title[:n], c+sep) {
				return strings.TrimSpace(title[n:])
			}
		}
	}
	return title
}

func (a *Archive) page(id string) string { return a.f.base.String() + "/details/" + id }

func (a *Archive) Search(ctx context.Context, text string, limit int) ([]Album, error) {
	words := strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.Is(unicode.Mn, r) })
	if len(words) == 0 {
		return nil, nil
	}
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = fmt.Sprintf(`(title:"%s" OR creator:"%s")`, w, w)
	}
	return a.query(ctx, strings.Join(parts, " AND "), limit)
}

type archiveFile struct {
	Name     string `json:"name"`
	Source   string `json:"source"`
	Format   string `json:"format"`
	Original flex   `json:"original"`
	Title    flex   `json:"title"`
	Track    flex   `json:"track"`
	Disc     flex   `json:"disc"`
	Creator  flex   `json:"creator"`
	Artist   flex   `json:"artist"`
	Length   flex   `json:"length"`
	Size     flex   `json:"size"`
	MD5      string `json:"md5"`
	Private  flex   `json:"private"`
}

func (a *Archive) Album(ctx context.Context, id string) (*Album, error) {
	if !archiveIDRe.MatchString(id) {
		return nil, fmt.Errorf("internet archive: identificador inválido %q", id)
	}
	var raw struct {
		Meta struct {
			ID         string `json:"identifier"`
			Title      flex   `json:"title"`
			Creator    flex   `json:"creator"`
			Date       flex   `json:"date"`
			Year       flex   `json:"year"`
			License    flex   `json:"licenseurl"`
			MediaType  flex   `json:"mediatype"`
			Collection flex   `json:"collection"`
			Restricted flex   `json:"access-restricted-item"`
		} `json:"metadata"`
		Files []archiveFile `json:"files"`
	}
	if err := a.f.json(ctx, a.f.base.String()+"/metadata/"+id, &raw); err != nil {
		return nil, fmt.Errorf("internet archive: %w", err)
	}
	m := raw.Meta
	if m.ID == "" {
		return nil, fmt.Errorf("internet archive: %q não existe", id)
	}
	if m.MediaType.first() != "audio" {
		return nil, fmt.Errorf("internet archive: %q não é um item de áudio", id)
	}
	if !OpenLicense(m.License.first()) {
		return nil, fmt.Errorf("%w: %s não declara licença Creative Commons nem domínio público", ErrNotAllowed, a.page(id))
	}
	streamOnly := false
	for _, c := range m.Collection {
		streamOnly = streamOnly || c == "stream_only"
	}
	if streamOnly || m.Restricted.first() == "true" {
		return nil, fmt.Errorf("%w: %s só pode ser ouvido no site", ErrNotAllowed, a.page(id))
	}

	alb := &Album{Source: SourceArchive, ID: m.ID, Title: albumName(m.Title.first(), m.Creator), Artist: strings.Join(m.Creator, ", "),
		Year: yearOf(m.Date.first()), License: m.License.first(), Page: a.page(m.ID)}
	if alb.Title == "" {
		alb.Title = m.ID
	}
	if alb.Year == "" {
		alb.Year = yearOf(m.Year.first())
	}

	groups := map[string][]archiveFile{}
	var order []string
	for _, f := range raw.Files {
		if audioRank(f, a.format) == 0 || f.Private.first() == "true" {
			continue
		}
		k := f.Name
		if o := f.Original.first(); f.Source == "derivative" && o != "" {
			k = o
		}
		k = strings.TrimSuffix(k, path.Ext(k))
		if groups[k] == nil {
			order = append(order, k)
		}
		groups[k] = append(groups[k], f)
	}
	for _, k := range order {
		alb.Tracks = append(alb.Tracks, a.track(alb, k, groups[k]))
	}
	sort.SliceStable(alb.Tracks, func(i, j int) bool {
		x, y := alb.Tracks[i], alb.Tracks[j]
		if x.Disc != y.Disc {
			return x.Disc < y.Disc
		}
		return x.Number < y.Number
	})
	return alb, nil
}

func audioRank(f archiveFile, format string) int {
	ext := strings.ToLower(path.Ext(f.Name))
	if ext != ".mp3" && ext != ".flac" && ext != ".ogg" {
		return 0
	}
	score := 1
	if format == "" {
		format = FormatMP3
	}
	if ext == "."+format {
		score += 100
	}
	if !strings.HasPrefix(strings.ToLower(f.Format), "64kb") {
		score += 10
	}
	if f.Source == "original" {
		score += 5
	}
	return score
}

func (a *Archive) track(alb *Album, stem string, files []archiveFile) Track {
	best := files[0]
	for _, f := range files[1:] {
		if audioRank(f, a.format) > audioRank(best, a.format) {
			best = f
		}
	}
	pick := func(get func(archiveFile) string) string {
		for _, f := range append([]archiveFile{best}, files...) {
			if v := get(f); v != "" {
				return v
			}
		}
		return ""
	}
	t := Track{
		Number:   leadingInt(pick(func(f archiveFile) string { return f.Track.first() })),
		Disc:     leadingInt(pick(func(f archiveFile) string { return f.Disc.first() })),
		Title:    pick(func(f archiveFile) string { return f.Title.first() }),
		Artist:   pick(func(f archiveFile) string { return f.Creator.first() }),
		Duration: parseLength(pick(func(f archiveFile) string { return f.Length.first() })),
		License:  alb.License,
		Ext:      strings.ToLower(path.Ext(best.Name)),
		MD5:      best.MD5,
	}
	if t.Artist == "" {
		t.Artist = pick(func(f archiveFile) string { return f.Artist.first() })
	}
	if t.Artist == "" {
		t.Artist = alb.Artist
	}
	if t.Title == "" {
		t.Title = path.Base(stem)
	}
	t.Size, _ = strconv.ParseInt(best.Size.first(), 10, 64)

	segs := strings.Split(best.Name, "/")
	for i := range segs {
		segs[i] = url.PathEscape(segs[i])
	}
	t.URL = a.f.base.String() + "/download/" + alb.ID + "/" + strings.Join(segs, "/")
	return t
}

func parseLength(s string) time.Duration {
	total := 0.0
	for _, p := range strings.Split(strings.TrimSpace(s), ":") {
		n, err := strconv.ParseFloat(p, 64)
		if err != nil || n < 0 || n > 1e6 {
			return 0
		}
		total = total*60 + n
	}
	return time.Duration(total * float64(time.Second))
}

func (a *Archive) ArtistAlbums(ctx context.Context, artist string, limit int) ([]Album, error) {
	if Fold(artist) == "" {
		return nil, nil
	}
	phrase := strings.NewReplacer(`"`, " ", `\`, " ").Replace(artist)
	found, err := a.query(ctx, fmt.Sprintf(`creator:"%s"`, phrase), limit)
	if err != nil {
		return nil, err
	}
	var out []Album
	failed := 0
	for _, s := range found {
		full, err := a.Album(ctx, s.ID)
		if err != nil {
			if !errors.Is(err, ErrNotAllowed) {
				failed++
			}
			if ctx.Err() != nil || failed >= 2 {
				return nil, err
			}
			continue
		}
		if keepArtist(full, artist) {
			out = append(out, *full)
		}
	}
	return out, nil
}

func keepArtist(alb *Album, artist string) bool {
	if sameName(alb.Artist, artist) {
		return len(alb.Tracks) > 0
	}
	var keep []Track
	for _, t := range alb.Tracks {
		if sameName(t.Artist, artist) {
			keep = append(keep, t)
		}
	}
	alb.Tracks = keep
	return len(keep) > 0
}

func (a *Archive) Fetch(ctx context.Context, t Track, dst *os.File) error {
	return a.f.file(ctx, t, dst)
}
