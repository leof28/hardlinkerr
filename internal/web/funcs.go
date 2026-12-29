package web

import (
	"fmt"
	"html/template"
	"strings"
	"time"

	"github.com/leof28/hardlinkerr/internal/app"
	"github.com/leof28/hardlinkerr/internal/config"
	"github.com/leof28/hardlinkerr/internal/jellystat"
	"github.com/leof28/hardlinkerr/internal/library"
)

func normalize(u string) string {
	u = strings.TrimRight(strings.TrimSpace(u), "/")
	if u != "" && !strings.HasPrefix(u, "http") {
		u = "http://" + u
	}
	return u
}

func newJelly(c config.Config) *jellystat.Client {
	return jellystat.New(c.JellystatURL, c.JellystatAPIKey, nil)
}

var frMonths = []string{"janv.", "févr.", "mars", "avr.", "mai", "juin", "juil.", "août", "sept.", "oct.", "nov.", "déc."}

func ago(t time.Time) string {
	if t.IsZero() {
		return "jamais"
	}
	d := time.Since(t)
	switch {
	case d < 0:
		return until(t)
	case d < time.Minute:
		return "à l'instant"
	case d < time.Hour:
		return fmt.Sprintf("il y a %d min", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("il y a %d h", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("il y a %d j", int(d.Hours()/24))
	}
	return frDate(t)
}

func until(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Until(t)
	switch {
	case d < time.Minute:
		return "dans moins d'une minute"
	case d < time.Hour:
		return fmt.Sprintf("dans %d min", int(d.Minutes())+1)
	case d < 24*time.Hour:
		return fmt.Sprintf("dans %d h %02d", int(d.Hours()), int(d.Minutes())%60)
	}
	return "le " + frDate(t)
}

func frDate(t time.Time) string {
	return fmt.Sprintf("%d %s %d", t.Day(), frMonths[t.Month()-1], t.Year())
}

func parseTime(s string) time.Time {
	for _, l := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(l, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// thumb rewrites TMDB image URLs to a small size (posters are ~40x smaller).
// Only https and inline image URLs are allowed through.
func thumb(u string, size string) template.URL {
	switch {
	case strings.HasPrefix(u, "data:image/"):
		return template.URL(u)
	case !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://"):
		return ""
	}
	if i := strings.Index(u, "/t/p/"); i >= 0 {
		rest := u[i+5:]
		if j := strings.Index(rest, "/"); j >= 0 {
			u = u[:i+5] + size + rest[j:]
		}
	}
	return template.URL(u)
}

func kindLabel(k string) string {
	switch k {
	case config.KindGenre:
		return "Genre"
	case config.KindStudio:
		return "Studio"
	case config.KindPlatform:
		return "Plateforme"
	}
	return k
}

func kindPlural(k string) string {
	switch k {
	case config.KindGenre:
		return "Genres"
	case config.KindStudio:
		return "Studios"
	case config.KindPlatform:
		return "Plateformes"
	}
	return k
}

func stateLabel(s string) string {
	switch s {
	case library.StateOK:
		return "Complet"
	case library.StatePartial:
		return "Partiel"
	case library.StateMissing:
		return "À lier"
	case library.StateNone:
		return "Aucun dossier"
	}
	return s
}

func plural(n int, one, many string) string {
	if n == 1 || n == -1 || n == 0 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

func num(n int) string {
	s := fmt.Sprint(n)
	if n < 10000 && n > -10000 {
		return s
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteRune(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

func pct(a, b int) int {
	if b <= 0 {
		return 0
	}
	p := a * 100 / b
	if p > 100 {
		p = 100
	}
	return p
}

// dur formats a duration in milliseconds: "1 h 52", "35 min".
func dur(ms int64) string {
	m := ms / 60000
	switch {
	case m < 1:
		return "< 1 min"
	case m < 60:
		return fmt.Sprintf("%d min", m)
	}
	return fmt.Sprintf("%d h %02d", m/60, m%60)
}

func unixTime(u int64) time.Time {
	if u == 0 {
		return time.Time{}
	}
	return time.Unix(u, 0)
}

// agoShort is a compact relative date for poster captions: "aujourd'hui", "3 j", "2 sem.", "5 mois".
func agoShort(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch days := int(d.Hours() / 24); {
	case d < 20*time.Hour:
		return "aujourd'hui"
	case days < 2:
		return "hier"
	case days < 14:
		return fmt.Sprintf("il y a %d j", days)
	case days < 60:
		return fmt.Sprintf("il y a %d sem.", days/7)
	case days < 365:
		return fmt.Sprintf("il y a %d mois", days/30)
	}
	return fmt.Sprintf("en %d", t.Year())
}

var funcs = template.FuncMap{
	"agoShort": agoShort,
	"dur":      dur,
	"unixTime": unixTime,
	"pctf":     func(f float64) string { return fmt.Sprintf("%.0f %%", f) },
	"pctw": func(f float64) int {
		if f > 100 {
			return 100
		}
		return int(f)
	},
	"bytes":      app.HumanBytes,
	"ago":        ago,
	"until":      until,
	"date":       frDate,
	"parseTime":  parseTime,
	"thumb":      thumb,
	"kindLabel":  kindLabel,
	"kindPlural": kindPlural,
	"stateLabel": stateLabel,
	"issueLabel": library.IssueLabel,
	"issueHelp":  library.IssueHelp,
	"plural":     plural,
	"num":        num,
	"pct":        pct,
	"join":       strings.Join,
	"kinds":      func() []string { return config.Kinds },
	"add":        func(a, b int) int { return a + b },
	"sub":        func(a, b int) int { return a - b },
	"eq0":        func(n int) bool { return n == 0 },
	"seconds": func(d time.Duration) string {
		if d < time.Second {
			return fmt.Sprintf("%d ms", d.Milliseconds())
		}
		return strings.Replace(fmt.Sprintf("%.1f s", d.Seconds()), ".", ",", 1)
	},
	"first": func(s []string) string {
		if len(s) == 0 {
			return ""
		}
		return s[0]
	},
	"dict": func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[fmt.Sprint(kv[i])] = kv[i+1]
		}
		return m
	},
	"isAuto": func(c config.CleanupConfig) bool { return c.Mode == config.CleanupAuto },
}
