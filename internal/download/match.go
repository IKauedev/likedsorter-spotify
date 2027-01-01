package download

import (
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type Wanted struct {
	Title    string
	Artists  []string
	Album    string
	Duration time.Duration
}

const durationTolerance = 10 * time.Second

var (
	featRe     = regexp.MustCompile(`(?i)\s*[\(\[]\s*(?:feat|ft|featuring)\b[^\)\]]*[\)\]]|\s+(?:feat\.?|ft\.|featuring)\s.*$`)
	remasterRe = regexp.MustCompile(`(?i)\s*[-–(\[]\s*(?:\d{4}\s+)?(?:digital(?:ly)?\s+)?remaster(?:ed|izad[oa])?(?:\s+\d{4})?(?:\s+version)?\s*[\)\]]?\s*$`)
)

var foldTable = func() map[rune]string {
	m := map[rune]string{'ß': "ss", 'æ': "ae", 'œ': "oe", 'ø': "o", 'ł': "l", 'đ': "d", 'ð': "d", 'þ': "th", 'ı': "i"}
	for base, variants := range map[string]string{
		"a": "áàâãäåāăą", "c": "çćčĉ", "d": "ď", "e": "éèêëēėęě", "g": "ğĝģ", "i": "íìîïīį", "k": "ķ", "l": "ĺľļ",
		"n": "ñńňņ", "o": "óòôõöōő", "r": "ŕř", "s": "śšşșŝ", "t": "ťţț", "u": "úùûüūůűų", "w": "ŵ", "y": "ýÿŷ", "z": "źžż",
	} {
		for _, r := range variants {
			m[r] = base
		}
	}
	return m
}()

func Fold(s string) string {
	var b strings.Builder
	space := false
	for _, r := range strings.ToLower(s) {
		if unicode.Is(unicode.Mn, r) || r == '\'' || r == '’' {
			continue
		}
		out, folded := foldTable[r]
		if !folded {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				space = true
				continue
			}
			out = string(r)
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteString(out)
	}
	return b.String()
}

func cleanTitle(s string) string {
	return Fold(remasterRe.ReplaceAllString(featRe.ReplaceAllString(s, ""), ""))
}

func titleVariants(t Track, artists []string) []string {
	base := cleanTitle(t.Title)
	out := []string{base}
	if num, rest, ok := strings.Cut(base, " "); ok && t.Number > 0 {
		if n, err := strconv.Atoi(num); err == nil && n == t.Number {
			out = append(out, rest)
		}
	}
	for _, v := range out[:len(out):len(out)] {
		for _, a := range append([]string{t.Artist}, artists...) {
			if a = Fold(a); a == "" {
				continue
			}
			if r, ok := strings.CutPrefix(v, a+" "); ok {
				out = append(out, r)
			}
			if r, ok := strings.CutSuffix(v, " "+a); ok {
				out = append(out, r)
			}
		}
	}
	return out
}

func sameTrack(w Wanted, t Track) bool {
	if w.Duration > 0 && t.Duration > 0 {
		if d := w.Duration - t.Duration; d > durationTolerance || d < -durationTolerance {
			return false
		}
	}
	want := cleanTitle(w.Title)
	if want == "" {
		return w.Title != "" && w.Title == t.Title
	}
	for _, v := range titleVariants(t, w.Artists) {
		if v == want {
			return true
		}
	}
	return false
}

func Match(w Wanted, albums []Album) (*Album, *Track) {
	var album *Album
	var track *Track
	want := cleanTitle(w.Album)
	for i := range albums {
		for j := range albums[i].Tracks {
			if !sameTrack(w, albums[i].Tracks[j]) {
				continue
			}
			if want != "" && cleanTitle(albums[i].Title) == want {
				return &albums[i], &albums[i].Tracks[j]
			}
			if track == nil {
				album, track = &albums[i], &albums[i].Tracks[j]
			}
		}
	}
	return album, track
}

func sameName(a, b string) bool {
	fa := Fold(a)
	return fa != "" && fa == Fold(b)
}
