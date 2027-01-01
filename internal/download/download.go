package download

import (
	"context"
	"errors"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	SourceArchive = "archive"
	SourceJamendo = "jamendo"
	SourceLocal   = "local"
)

const (
	FormatMP3  = "mp3"
	FormatFLAC = "flac"
	FormatOGG  = "ogg"
)

var ErrNotAllowed = errors.New("download não autorizado pela fonte")

type Track struct {
	Disc, Number int
	Title        string
	Artist       string
	Duration     time.Duration
	License      string
	Ext          string
	Size         int64
	URL          string
	MD5          string
	Path         string
}

func (t Track) key() string { return t.URL + "\x00" + t.Path }

type Album struct {
	Source  string
	ID      string
	Title   string
	Artist  string
	Year    string
	License string
	Page    string
	Tracks  []Track
	Blocked int
}

func (a Album) Ref() string { return a.Source + ":" + a.ID }

func (a Album) Label() string {
	s := a.Title
	if a.Artist != "" {
		s = a.Artist + ": " + a.Title
	}
	if a.Year != "" && !strings.Contains(a.Title, a.Year) {
		s += " (" + a.Year + ")"
	}
	return s
}

type Provider interface {
	Name() string
	Search(ctx context.Context, text string, limit int) ([]Album, error)
	Album(ctx context.Context, id string) (*Album, error)
	ArtistAlbums(ctx context.Context, artist string, limit int) ([]Album, error)
	Fetch(ctx context.Context, t Track, dst *os.File) error
}

var (
	archiveIDRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,120}$`)
	jamendoIDRe  = regexp.MustCompile(`^[0-9]{1,12}$`)
	jamendoURLRe = regexp.MustCompile(`^/(?:[a-z]{2}/)?album/([0-9]{1,12})(?:/|$)`)
)

func ParseRef(s string) (source, id string, ok bool) {
	s = strings.TrimSpace(s)
	if src, rest, found := strings.Cut(s, ":"); found {
		switch src {
		case SourceArchive:
			return src, rest, archiveIDRe.MatchString(rest)
		case SourceJamendo:
			return src, rest, jamendoIDRe.MatchString(rest)
		case SourceLocal:
			return src, rest, rest != ""
		}
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return "", "", false
	}
	switch strings.TrimPrefix(strings.ToLower(u.Host), "www.") {
	case "archive.org":
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 2 && (parts[0] == "details" || parts[0] == "download") && archiveIDRe.MatchString(parts[1]) {
			return SourceArchive, parts[1], true
		}
	case "jamendo.com":
		if m := jamendoURLRe.FindStringSubmatch(u.Path); m != nil {
			return SourceJamendo, m[1], true
		}
	}
	return "", "", false
}

func OpenLicense(license string) bool {
	u, err := url.Parse(strings.TrimSpace(license))
	if err != nil {
		return false
	}
	host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	return host == "creativecommons.org" &&
		(strings.HasPrefix(u.Path, "/licenses/") || strings.HasPrefix(u.Path, "/publicdomain/"))
}
