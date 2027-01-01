package httpapi

import (
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Numbered sources in an answer. Providers cite in four ways: xAI writes
// [[1]](url) into the text, OpenAI writes ([host](url)) and says where,
// Claude names the passages a source supports, Google the sentences. When an
// answer is finished its citations are written into it in one form,
// [[n]](https://…), with n the place in the source list. It is ordinary
// Markdown, so the numbers are links in the chat, after a reload, in a
// shared chat and in an exported file.

// chatCite is one place a provider's citation names: characters of the
// reply's text, end exclusive.
type chatCite struct {
	url        string
	start, end int
}

// chatMaxCites bounds the places kept for one reply, and chatMaxCitesHere
// the numbers put behind one passage.
const (
	chatMaxCites     = 400
	chatMaxCitesHere = 4
)

var (
	// chatCiteMark is a numbered source in an answer.
	// (An address may hold brackets in pairs, as many Wikipedia pages do.)
	chatCiteMark = regexp.MustCompile(`\[\[(\d{1,3})\]\]\((https://(?:[^\s()<>]|\([^\s()<>]*\))+)\)`)
	// chatCiteMarkSpaced is one with the space Janus puts before it.
	chatCiteMarkSpaced = regexp.MustCompile(`[ \t]?` + chatCiteMark.String())
	// chatInlineLink is a Markdown link, with the brackets OpenAI puts
	// around its own.
	chatInlineLink = regexp.MustCompile(`^\s*\(?(?:\[[^\[\]]*\]\((?:[^\s()]|\([^\s()]*\))+\)(?:[,;]\s*)?)+\)?\s*$`)
)

// chatCiteURL is a source's address as it goes into the text, or "" for one
// that must not: only https, and nothing that could end the link early.
func chatCiteURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return ""
	}
	return strings.NewReplacer("(", "%28", ")", "%29", "<", "%3C", ">", "%3E", " ", "%20", "|", "%7C", "`", "%60").Replace(u.String())
}

// beginCall notes that a request of this reply starts: what it cites counts
// from the text written so far.
func (r *chatLiveRun) beginCall() {
	r.mu.Lock()
	n := utf8.RuneCountInString(r.content.String())
	r.mu.Unlock()
	r.extras.mu.Lock()
	r.extras.from = n
	r.extras.mu.Unlock()
}

// searchBy notes whose search the current request got.
func (e *chatExtras) searchBy(who string) {
	e.mu.Lock()
	e.by = who
	e.mu.Unlock()
}

// searchInstead notes that Janus searches because the provider, who, refused.
func (e *chatExtras) searchInstead(who string) {
	e.mu.Lock()
	e.instead = who
	e.mu.Unlock()
}

// addPlace keeps where a citation belongs. The end 0 means the provider did
// not say.
func (e *chatExtras) addPlace(rawURL string, start, end int) {
	if start < 0 || end <= start || chatCiteURL(rawURL) == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.cites) < chatMaxCites {
		e.cites = append(e.cites, chatCite{url: rawURL, start: e.from + start, end: e.from + end})
	}
}

// dropPlaces forgets the places: the text they point into is gone or changed.
func (e *chatExtras) dropPlaces() {
	e.mu.Lock()
	e.cites = nil
	e.mu.Unlock()
}

// cite returns the finished text with its sources numbered, and puts the
// source list in the order of the numbers.
func (e *chatExtras) cite(text string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.cites) == 0 && !chatCiteMark.MatchString(text) {
		return text
	}
	type mark struct {
		from, to int // characters replaced (equal: put in between)
		urls     []string
	}
	chars := []rune(text)
	code := chatCodeSpans(text)
	marks := map[[2]int]*mark{}
	put := func(from, to int, u string) {
		m := marks[[2]int{from, to}]
		if m == nil {
			m = &mark{from: from, to: to}
			marks[[2]int{from, to}] = m
		}
		if !slices.Contains(m.urls, u) {
			m.urls = append(m.urls, u)
		}
	}
	// The markers already in the text (xAI writes them; a model can copy
	// them from an earlier answer) are numbered anew.
	at := 0
	bytesDone := 0
	written := [][2]int{}
	for _, loc := range chatCiteMark.FindAllStringSubmatchIndex(text, -1) {
		at += utf8.RuneCountInString(text[bytesDone:loc[0]])
		to := at + utf8.RuneCountInString(text[loc[0]:loc[1]])
		if !code.has(at) {
			put(at, to, text[loc[4]:loc[5]])
			written = append(written, [2]int{at, to})
		}
		at, bytesDone = to, loc[1]
	}
	for _, c := range e.cites {
		if c.end > len(chars) || slices.ContainsFunc(written, func(w [2]int) bool { return c.start < w[1] && w[0] < c.end && c.end-c.start <= w[1]-w[0]+2 }) {
			continue
		}
		if chatInlineLink.MatchString(string(chars[c.start:c.end])) {
			// The passage is the link itself: a number takes its place.
			put(c.start, c.end, c.url)
			continue
		}
		if end := chatCiteEnd(chars, c.end); !code.has(end) && !code.has(end-1) {
			put(end, end, c.url)
		}
	}
	order := make([]*mark, 0, len(marks))
	for _, m := range marks {
		order = append(order, m)
	}
	slices.SortFunc(order, func(a, b *mark) int {
		if a.from != b.from {
			return a.from - b.from
		}
		return a.to - b.to
	})
	// Number the sources in the order they are read.
	var numbered []chatSource
	number := func(raw string) int {
		for i, s := range numbered {
			if s.URL == raw || chatCiteURL(s.URL) == chatCiteURL(raw) {
				return i + 1
			}
		}
		src := chatSource{URL: raw}
		if u, err := url.Parse(raw); err == nil {
			src.Host = strings.TrimPrefix(u.Hostname(), "www.")
		}
		for _, s := range e.Sources {
			if s.URL == raw || chatCiteURL(s.URL) == chatCiteURL(raw) {
				src = s
				break
			}
		}
		numbered = append(numbered, src)
		return len(numbered)
	}
	var out strings.Builder
	done, marked := 0, false
	for _, m := range order {
		if m.from < done {
			continue // inside one that was replaced
		}
		out.WriteString(string(chars[done:m.from]))
		if beside := marked && m.from == done; !beside && m.from > 0 && !unicode.IsSpace(chars[m.from-1]) {
			out.WriteString(" ")
		}
		for i, u := range m.urls {
			if link := chatCiteURL(u); link != "" && i < chatMaxCitesHere {
				out.WriteString("[[" + strconv.Itoa(number(u)) + "]](" + link + ")")
			}
		}
		done, marked = m.to, true
	}
	out.WriteString(string(chars[done:]))
	used := len(numbered) // every number in the text has its entry in the list
	for _, s := range e.Sources {
		if !slices.ContainsFunc(numbered, func(n chatSource) bool { return n.URL == s.URL }) {
			numbered = append(numbered, s)
		}
	}
	e.Sources = numbered[:min(len(numbered), max(chatMaxSources, used))]
	e.cites = nil
	return out.String()
}

// chatCiteEnd moves a place to where a number reads well: before the spaces
// and line breaks a passage ends with, inside the last cell of a table row,
// and behind bold or italics that are still open there.
func chatCiteEnd(chars []rune, end int) int {
	end = chatCiteCell(chars, chatTrimEnd(chars, end))
	line := end
	for line > 0 && chars[line-1] != '\n' {
		line--
	}
	open := strings.Count(string(chars[line:end]), "**")%2 == 1
	if open {
		for i := end; i+1 < len(chars) && chars[i] != '\n'; i++ {
			if chars[i] == '*' && chars[i+1] == '*' {
				return i + 2
			}
		}
	}
	// Not inside a word, nor between a letter or an emoji and the marks that
	// belong to it.
	for end > 0 && end < len(chars) && (chatInWord(chars[end-1]) && chatInWord(chars[end]) || chatJoined(chars[end-1], chars[end])) {
		end++
	}
	return end
}

func chatTrimEnd(chars []rune, end int) int {
	for end > 0 && unicode.IsSpace(chars[end-1]) {
		end--
	}
	return end
}

// chatInWord reports a character of a word that has spaces around it. In
// scripts written without spaces the next sentence would be the same word.
func chatInWord(c rune) bool {
	return (unicode.IsLetter(c) || unicode.IsDigit(c)) &&
		!unicode.In(c, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Bopomofo, unicode.Thai, unicode.Lao, unicode.Khmer, unicode.Myanmar)
}

// chatJoined reports that next is drawn as one sign with prev: an accent, a
// vowel mark, a skin tone, or the next part of a joined emoji.
func chatJoined(prev, next rune) bool {
	const joiner = '\u200d'
	return unicode.IsMark(next) || next == joiner || prev == joiner || (next >= 0x1F3FB && next <= 0x1F3FF)
}

// chatTableRule is the line under the head of a Markdown table.
var chatTableRule = regexp.MustCompile(`^[ \t>]*\|?[ \t]*:?-+:?[ \t]*(?:\|[ \t]*:?-+:?[ \t]*)*\|?[ \t]*$`)

// chatCiteCell moves a place that is behind a bar of a table to the end of
// the cell before that bar: what follows a row's last bar is not shown, and
// a number in the line under the head would undo the table.
func chatCiteCell(chars []rune, end int) int {
	lineOf := func(at int) (from, to int) {
		for from = at; from > 0 && chars[from-1] != '\n'; from-- {
		}
		for to = at; to < len(chars) && chars[to] != '\n'; to++ {
		}
		return from, to
	}
	isRule := func(from, to int) bool {
		line := string(chars[from:to])
		return strings.Contains(line, "|") && chatTableRule.MatchString(line)
	}
	for at := end; at > 0; {
		from, to := lineOf(at)
		rule := isRule(from, to)
		if chars[at-1] != '|' && !rule || at > 1 && chars[at-2] == '\\' {
			return at
		}
		// In a table: the line under its head is this one, the next one or
		// above, with no empty line in between.
		table := rule
		if !table && to < len(chars) {
			table = isRule(lineOf(to + 1))
		}
		for up, down := from, to; !table && up > 0 && strings.TrimSpace(string(chars[up:down])) != ""; {
			up, down = lineOf(up - 1)
			table = isRule(up, down)
		}
		if !table {
			return at
		}
		if rule || strings.Trim(string(chars[from:at-1]), " \t>") == "" {
			if from == 0 {
				return end
			}
			at = chatTrimEnd(chars, from-1) // the row above
			continue
		}
		at = chatTrimEnd(chars, at-1)
	}
	return end
}

// chatSpans are stretches of characters, end exclusive.
type chatSpans [][2]int

func (s chatSpans) has(at int) bool {
	return slices.ContainsFunc(s, func(v [2]int) bool { return at >= v[0] && at < v[1] })
}

var chatCode = regexp.MustCompile("(?s)```.*?(?:```|$)|`[^`\n]+`|\\$\\$.*?\\$\\$|\\]\\((?:[^()\\s]|\\([^()\\s]*\\))*\\)")

// chatCodeSpans are the parts of a text a source number must not go into:
// code, formulas and the addresses of links.
func chatCodeSpans(text string) chatSpans {
	var out chatSpans
	at, done := 0, 0
	for _, loc := range chatCode.FindAllStringIndex(text, -1) {
		at += utf8.RuneCountInString(text[done:loc[0]])
		n := utf8.RuneCountInString(text[loc[0]:loc[1]])
		out = append(out, [2]int{at, at + n})
		at, done = at+n, loc[1]
	}
	return out
}

// chatGoogleRedirect is the host Google puts in front of its sources.
const chatGoogleRedirect = "vertexaisearch.cloud.google.com"

// chatGoogleMarks are the source numbers of an answer Google grounded. Their
// addresses are long, stop working and are for the person who asked: later
// questions to a model leave them out.
var chatGoogleMarks = regexp.MustCompile(`[ \t]?\[\[\d{1,3}\]\]\(https://vertexaisearch\.cloud\.google\.com/[^\s()]*\)`)

// chatGoogleLink is one of Google's addresses in a list of sources.
var chatGoogleLink = regexp.MustCompile(`\]\(https://vertexaisearch\.cloud\.google\.com/[^\s()]*\)`)

// chatForModel is an earlier answer, or a file made from one, as a model
// reads it later: without Google's addresses.
func chatForModel(text string) string {
	return chatGoogleLink.ReplaceAllString(chatGoogleMarks.ReplaceAllString(text, ""), "]")
}

var chatLink = regexp.MustCompile(`(?i)\bhttps?://\S|\bwww\.\S`)

// chatHasLink reports a message with a web address in it.
func chatHasLink(text string) bool { return chatLink.MatchString(text) }
