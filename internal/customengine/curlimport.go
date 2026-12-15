package customengine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Guess is one value the curl import replaced with a placeholder, for the
// UI to show (and the administrator to undo).
type Guess struct {
	// Where is the value's location, for example "body.input.prompt".
	Where       string `json:"where"`
	Original    any    `json:"original"`
	Placeholder string `json:"placeholder"`
}

const keptOut = "kept out: set this in the upstream's key or header policy"

// ImportCurl turns a curl command line (as engines document their API) into
// a template section for an operation: method, relative path, non-secret
// headers and body, with likely values replaced by placeholders (returned
// as guesses). The response defaults to a raw sync answer; the warnings say
// what still needs a look.
func ImportCurl(cmd, operation string) (Section, []Guess, []string, error) {
	var sec Section
	if _, ok := Placeholders[operation]; !ok {
		return sec, nil, nil, fmt.Errorf("operation %q cannot be imported; use one of image, image_edit or video", operation)
	}
	args, err := shellSplit(cmd)
	if err != nil {
		return sec, nil, nil, err
	}
	if len(args) > 0 && (args[0] == "curl" || strings.HasSuffix(args[0], "/curl") || args[0] == "curl.exe") {
		args = args[1:]
	}
	c := &curlCmd{}
	if err := c.parse(args); err != nil {
		return sec, nil, c.warnings, err
	}
	if c.url == "" {
		return sec, nil, c.warnings, fmt.Errorf("the curl command has no URL")
	}
	raw := c.url
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return sec, nil, c.warnings, fmt.Errorf("the URL %q cannot be read", c.url)
	}
	warnings := c.warnings
	warnings = append(warnings, fmt.Sprintf("the upstream's base URL should be %s://%s (paths in the template are relative to it)", u.Scheme, u.Host))
	if u.User != nil {
		warnings = append(warnings, "credentials in the URL were "+keptOut)
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			if SecretHeader(k, "") {
				q.Del(k)
				warnings = append(warnings, fmt.Sprintf("query parameter %s %s", k, keptOut))
			}
		}
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
	}

	rq := Request{Method: strings.ToUpper(c.method), Path: path, ContentType: ContentJSON}
	ctHeader := ""
	for _, h := range c.headers {
		name, value, ok := strings.Cut(h, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" {
			warnings = append(warnings, fmt.Sprintf("header %q cannot be read; left out", h))
			continue
		}
		switch strings.ToLower(name) {
		case "content-type":
			ctHeader = strings.ToLower(value)
			continue
		case "content-length", "host", "user-agent":
			continue
		}
		if SecretHeader(name, value) {
			warnings = append(warnings, fmt.Sprintf("header %s %s", name, keptOut))
			continue
		}
		if !headerNameRE.MatchString(name) {
			warnings = append(warnings, fmt.Sprintf("header %q is not a valid name; left out", name))
			continue
		}
		if rq.Headers == nil {
			rq.Headers = map[string]string{}
		}
		rq.Headers[name] = value
	}

	switch {
	case len(c.form) > 0:
		rq.ContentType = ContentMultipart
		body := map[string]any{}
		for _, f := range c.form {
			k, v, ok := strings.Cut(f, "=")
			if !ok || k == "" {
				warnings = append(warnings, fmt.Sprintf("form field %q cannot be read; left out", f))
				continue
			}
			if strings.HasPrefix(v, "@") || strings.HasPrefix(v, "<") {
				ph := fileFieldGuess(k)
				if ph == "" || !placeholderAllowed(operation, ph) {
					warnings = append(warnings, fmt.Sprintf("file field %s is left out; place an input file there if the engine needs one", k))
					continue
				}
				if rq.Files == nil {
					rq.Files = map[string]FileSpec{}
				}
				rq.Files[ph] = FileSpec{Field: k, As: FilePart}
				c.guesses = append(c.guesses, Guess{Where: "files." + ph, Original: v, Placeholder: "{{" + ph + "}}"})
				continue
			}
			if i := strings.Index(v, ";type="); i >= 0 {
				v = v[:i]
			}
			body[k] = strings.Trim(v, `"`)
		}
		rq.Body = body
	case c.json || len(c.data) > 0:
		data := strings.Join(c.data, "&")
		if c.json {
			data = strings.Join(c.data, "")
		}
		if strings.HasPrefix(data, "@") {
			warnings = append(warnings, "the body is read from a file ("+data+"); paste the file's content instead")
			break
		}
		trimmed := strings.TrimSpace(data)
		var doc any
		dec := json.NewDecoder(bytes.NewReader([]byte(trimmed)))
		dec.UseNumber()
		isJSON := (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && dec.Decode(&doc) == nil
		switch {
		case isJSON:
			rq.Body = doc
		case c.json || strings.Contains(ctHeader, "json"):
			return sec, nil, warnings, fmt.Errorf("the body is not valid JSON")
		default:
			vals, err := url.ParseQuery(trimmed)
			if err != nil {
				return sec, nil, warnings, fmt.Errorf("the body is neither JSON nor form fields: %v", err)
			}
			rq.ContentType = ContentForm
			body := map[string]any{}
			for k, v := range vals {
				body[k] = v[0]
			}
			rq.Body = body
		}
	}
	if rq.Method == "" {
		rq.Method = "GET"
		if rq.Body != nil || c.json || len(c.data) > 0 || len(c.form) > 0 {
			rq.Method = "POST"
		}
	}
	if strings.Contains(ctHeader, "multipart") && rq.ContentType != ContentMultipart {
		warnings = append(warnings, "the Content-Type header says multipart but the command sends no -F fields")
	}

	guesses := c.guesses
	if rq.Body != nil {
		rq.Body, guesses = guessPlaceholders(rq.Body, operation, guesses)
	}
	sec.Request = rq
	sec.Response = Response{Mode: ModeSync, Result: Result{Type: ResultRaw}}
	placed := sec.Placed()
	if !placed[PhPrompt] {
		warnings = append(warnings, "no prompt was found; put {{prompt}} where the engine expects it")
	}
	if operation == OpImageEdit && !placed[PhImage] {
		warnings = append(warnings, "no input image was found; add a files entry for image")
	}
	warnings = append(warnings, "check the response settings: the answer is assumed to be the media itself (raw)")
	return sec, guesses, warnings, nil
}

func fileFieldGuess(k string) string {
	k = strings.ToLower(k)
	switch {
	case strings.Contains(k, "mask"):
		return PhMask
	case strings.Contains(k, "image"), strings.Contains(k, "img"), strings.Contains(k, "init"),
		strings.Contains(k, "reference"), k == "file", k == "input":
		return PhImage
	}
	return ""
}

var (
	sizeValueRE = regexp.MustCompile(`^\d{2,5}\s*[x×*]\s*\d{2,5}$`)
	numberKeys  = map[string]string{
		"width": PhWidth, "height": PhHeight, "num_frames": PhFrames, "frames": PhFrames, "fps": PhFPS,
		"seed": PhSeed, "steps": PhSteps, "num_inference_steps": PhSteps, "guidance_scale": PhGuidance,
	}
)

// looksLikeSentence reports a string that reads like a prompt.
func looksLikeSentence(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) < 8 || strings.Contains(s, "{{") || strings.Contains(s, "://") || strings.HasPrefix(s, "data:") {
		return false
	}
	words := strings.Fields(s)
	if len(words) < 2 {
		return false
	}
	letters := 0
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r > 127 || r == ' ' {
			letters++
		}
	}
	return letters*10 >= len([]rune(s))*7
}

// guessPlaceholders replaces likely values in a body with placeholders.
func guessPlaceholders(body any, op string, guesses []Guess) (any, []Guess) {
	type cand struct {
		parent map[string]any
		key    string
		where  string
		val    string
	}
	var prompts []cand
	var walk func(node any, where string)
	walk = func(node any, where string) {
		switch n := node.(type) {
		case map[string]any:
			for _, k := range sortedKeys(n) {
				at := where + "." + k
				switch v := n[k].(type) {
				case map[string]any, []any:
					walk(v, at)
				case string:
					lk := strings.ToLower(k)
					switch {
					case sizeValueRE.MatchString(strings.TrimSpace(v)) && placeholderAllowed(op, PhSize):
						n[k] = "{{size}}"
						guesses = append(guesses, Guess{Where: at, Original: v, Placeholder: "{{size}}"})
					case numberKeys[lk] != "" && isNumeric(v) && placeholderAllowed(op, numberKeys[lk]):
						ph := "{{" + numberKeys[lk] + "}}"
						n[k] = ph
						guesses = append(guesses, Guess{Where: at, Original: v, Placeholder: ph})
					case looksLikeSentence(v) && strings.Contains(lk, "negative"):
						n[k] = "{{negative_prompt}}"
						guesses = append(guesses, Guess{Where: at, Original: v, Placeholder: "{{negative_prompt}}"})
					case looksLikeSentence(v):
						prompts = append(prompts, cand{parent: n, key: k, where: at, val: v})
					}
				case json.Number, float64:
					if ph := numberKeys[strings.ToLower(k)]; ph != "" && placeholderAllowed(op, ph) {
						n[k] = "{{" + ph + "}}"
						guesses = append(guesses, Guess{Where: at, Original: v, Placeholder: "{{" + ph + "}}"})
					}
				}
			}
		case []any:
			for i, v := range n {
				walk(v, fmt.Sprintf("%s[%d]", where, i))
			}
		}
	}
	// A bare sentence as the whole body or an array element has no key;
	// only objects are searched.
	walk(body, "body")
	if len(prompts) > 0 {
		best := slices.IndexFunc(prompts, func(c cand) bool { return strings.Contains(strings.ToLower(c.key), "prompt") })
		if best < 0 {
			best = 0
		}
		p := prompts[best]
		p.parent[p.key] = "{{prompt}}"
		guesses = append(guesses, Guess{Where: p.where, Original: p.val, Placeholder: "{{prompt}}"})
	}
	return body, guesses
}

func isNumeric(s string) bool {
	_, ok := toFloat(s)
	return ok
}

// curlCmd collects what a curl command line sets.
type curlCmd struct {
	method   string
	url      string
	headers  []string
	data     []string
	json     bool
	form     []string
	warnings []string
	guesses  []Guess
}

// curl options that take a value and are ignored (with a note when they
// matter).
var curlIgnoredWithArg = map[string]string{
	"-o": "", "--output": "", "-m": "", "--max-time": "", "--connect-timeout": "", "-w": "", "--write-out": "",
	"-A": "", "--user-agent": "", "-e": "", "--referer": "", "--retry": "", "-x": "the proxy setting is not part of the template",
	"--proxy": "the proxy setting is not part of the template", "-T": "uploading a file is not supported",
	"--upload-file": "uploading a file is not supported", "--cacert": "", "--cert": "", "--key": "",
}

// curl boolean options that are ignored.
var curlBoolShort = "sSLvikfNgGIZ#"

func (c *curlCmd) parse(args []string) error {
	for i := 0; i < len(args); i++ {
		a := args[i]
		next := func(name string) (string, error) {
			if i+1 >= len(args) {
				return "", fmt.Errorf("curl option %s has no value", name)
			}
			i++
			return args[i], nil
		}
		if a == "--" {
			if i+1 < len(args) && c.url == "" {
				c.url = args[i+1]
			}
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			if c.url == "" {
				c.url = a
			} else {
				c.warnings = append(c.warnings, fmt.Sprintf("extra argument %q ignored", a))
			}
			continue
		}
		if strings.HasPrefix(a, "--") {
			name, val, hasVal := strings.Cut(a, "=")
			get := func() (string, error) {
				if hasVal {
					return val, nil
				}
				return next(name)
			}
			switch name {
			case "--request", "--header", "--data", "--data-raw", "--data-binary", "--data-ascii", "--data-urlencode",
				"--json", "--form", "--form-string", "--url", "--user", "--cookie":
				v, err := get()
				if err != nil {
					return err
				}
				c.apply(name, v)
			default:
				if note, ok := curlIgnoredWithArg[name]; ok {
					if _, err := get(); err != nil {
						return err
					}
					if note != "" {
						c.warnings = append(c.warnings, name+": "+note)
					}
				} else if !slices.Contains([]string{"--silent", "--show-error", "--location", "--verbose", "--include",
					"--insecure", "--compressed", "--fail", "--no-buffer", "--http1.1", "--http2", "--globoff", "--get"}, name) {
					c.warnings = append(c.warnings, fmt.Sprintf("option %s ignored", name))
				}
				if name == "--get" {
					c.method = "GET"
				}
			}
			continue
		}
		// Short options, possibly combined (-sS) or with an attached
		// value (-XPOST, -H'X: y').
		for j := 1; j < len(a); j++ {
			ch := a[j]
			opt := "-" + string(ch)
			if strings.IndexByte("XHdFbu", ch) >= 0 || hasKey(curlIgnoredWithArg, opt) {
				v := a[j+1:]
				if v == "" {
					var err error
					if v, err = next(opt); err != nil {
						return err
					}
				}
				if strings.IndexByte("XHdFbu", ch) >= 0 {
					c.apply(opt, v)
				} else if note := curlIgnoredWithArg[opt]; note != "" {
					c.warnings = append(c.warnings, opt+": "+note)
				}
				break
			}
			if strings.IndexByte(curlBoolShort, ch) < 0 {
				c.warnings = append(c.warnings, fmt.Sprintf("option %s ignored", opt))
			}
			if ch == 'G' {
				c.method = "GET"
			}
			if ch == 'I' {
				c.method = "HEAD"
			}
		}
	}
	return nil
}

func hasKey(m map[string]string, k string) bool {
	_, ok := m[k]
	return ok
}

func (c *curlCmd) apply(opt, v string) {
	switch opt {
	case "-X", "--request":
		c.method = strings.ToUpper(v)
	case "-H", "--header":
		c.headers = append(c.headers, v)
	case "-d", "--data", "--data-raw", "--data-binary", "--data-ascii":
		c.data = append(c.data, v)
	case "--data-urlencode":
		if k, val, ok := strings.Cut(v, "="); ok {
			c.data = append(c.data, url.QueryEscape(k)+"="+url.QueryEscape(val))
		} else {
			c.data = append(c.data, url.QueryEscape(v))
		}
	case "--json":
		c.json = true
		c.data = append(c.data, v)
	case "-F", "--form", "--form-string":
		c.form = append(c.form, v)
	case "--url":
		c.url = v
	case "-u", "--user":
		c.warnings = append(c.warnings, "the user and password (-u) were "+keptOut)
	case "-b", "--cookie":
		c.warnings = append(c.warnings, "cookies (-b) were "+keptOut)
	}
}

// shellSplit splits a command line the way a POSIX shell would for the
// cases curl examples use: single and double quotes, $'…', backslash
// escapes and line continuations.
func shellSplit(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inWord := false
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == '\\':
			if i+1 < len(rs) {
				i++
				if rs[i] == '\n' || rs[i] == '\r' {
					if rs[i] == '\r' && i+1 < len(rs) && rs[i+1] == '\n' {
						i++
					}
					continue
				}
				cur.WriteRune(rs[i])
				inWord = true
			}
		case r == '\'':
			end := indexRune(rs, i+1, '\'')
			if end < 0 {
				return nil, fmt.Errorf("unclosed single quote in the curl command")
			}
			cur.WriteString(string(rs[i+1 : end]))
			i, inWord = end, true
		case r == '$' && i+1 < len(rs) && rs[i+1] == '\'':
			i += 2
			for ; i < len(rs) && rs[i] != '\''; i++ {
				if rs[i] == '\\' && i+1 < len(rs) {
					i++
					switch rs[i] {
					case 'n':
						cur.WriteByte('\n')
					case 't':
						cur.WriteByte('\t')
					case 'r':
						cur.WriteByte('\r')
					default:
						cur.WriteRune(rs[i])
					}
					continue
				}
				cur.WriteRune(rs[i])
			}
			if i >= len(rs) {
				return nil, fmt.Errorf("unclosed $' quote in the curl command")
			}
			inWord = true
		case r == '"':
			i++
			for ; i < len(rs) && rs[i] != '"'; i++ {
				if rs[i] == '\\' && i+1 < len(rs) && strings.ContainsRune("\"\\$`\n", rs[i+1]) {
					i++
					if rs[i] == '\n' {
						continue
					}
				}
				cur.WriteRune(rs[i])
			}
			if i >= len(rs) {
				return nil, fmt.Errorf("unclosed double quote in the curl command")
			}
			inWord = true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if inWord {
				args = append(args, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteRune(r)
			inWord = true
		}
	}
	if inWord {
		args = append(args, cur.String())
	}
	return args, nil
}

func indexRune(rs []rune, from int, r rune) int {
	for i := from; i < len(rs); i++ {
		if rs[i] == r {
			return i
		}
	}
	return -1
}
