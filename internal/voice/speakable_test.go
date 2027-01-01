package voice

import (
	"slices"
	"strings"
	"testing"
)

// said feeds a reply in pieces of n letters, as a model writes it.
func said(text string, n int) []string {
	var s Sentences
	var out []string
	for piece := range slices.Chunk([]rune(text), n) {
		out = append(out, s.Add(string(piece))...)
	}
	return append(out, s.End()...)
}

func TestSentences(t *testing.T) {
	for _, c := range []struct {
		name, text string
		want       []string
	}{
		{"English", "The Eiffel Tower is 330 meters tall. It opened in 1889. Shall I say more?",
			[]string{"The Eiffel Tower is 330 meters tall.", "It opened in 1889.", "Shall I say more?"}},
		{"short forms", "Dr. Smith met Mr. J. R. Brown at 3.5 km, e.g. in St. Louis. Then he left.",
			[]string{"Dr. Smith met Mr. J. R. Brown at 3.5 km,", "e.g. in St. Louis.", "Then he left."}},
		{"short ones go together", "Yes. That is right.", []string{"Yes. That is right."}},
		{"only a short one", "Yes.", []string{"Yes."}},
		{"German", "Am 3. Mai kommt z.B. Frau Dr. Weber. Um 8 Uhr geht es los!", []string{"Am 3. Mai kommt z.B. Frau Dr. Weber.", "Um 8 Uhr geht es los!"}},
		{"French", "M. Dupont habite à Paris. Il dit : « Bonjour ! » Puis il part.", []string{"M. Dupont habite à Paris.", "Il dit: « Bonjour! »", "Puis il part."}},
		{"Spanish", "¿Cómo está la Sra. López? ¡Muy bien, gracias!", []string{"¿Cómo está la Sra. López?", "¡Muy bien, gracias!"}},
		{"Chinese", "你好。今天天气很好！我们去公园吧？", []string{"你好。", "今天天气很好！", "我们去公园吧？"}},
		{"Hindi", "यह एक वाक्य है। यह दूसरा वाक्य है।", []string{"यह एक वाक्य है।", "यह दूसरा वाक्य है।"}},
		{"Arabic", "كيف حالك اليوم؟ أنا بخير شكرا.", []string{"كيف حالك اليوم؟", "أنا بخير شكرا."}},
		{"code", "Use this loop:\n\n```go\nfor i := range 3 {\n\tfmt.Println(i)\n}\n```\n\nIt prints three numbers.",
			[]string{"Use this loop:", "It prints three numbers."}},
		{"code that never ends", "Here you are:\n```\nrm -rf x. Then y.", []string{"Here you are:"}},
		{"table", "These are the sizes.\n\n| City | People |\n|---|---|\n| Rome | 2.8 M. |\n\nRome is the largest.", []string{"These are the sizes.", "Rome is the largest."}},
		{"links", "Read [the guide](https://a.example/x?y=1.2) or https://b.example/z. It is [short][1].", []string{"Read the guide or.", "It is short."}},
		{"citations", "It is 21 degrees [1][2] in Rome【3†source】. Bring a hat.", []string{"It is 21 degrees in Rome.", "Bring a hat."}},
		{"marks", "## Your plan\n- **Monday**: run `5 km`\n- *Tuesday*: rest 😀\n1. Eat well\n\n---\nsnake_case stays.",
			[]string{"Your plan", "Monday: run 5 km", "Tuesday: rest", "1. Eat well", "snake_case stays."}},
		{"formula", "The area is this:\n$$\nA = \\pi r^2. B\n$$\nThat is \\(x^2\\) all of it.", []string{"The area is this:", "That is all of it."}},
		{"a price is no formula", "It costs $5 to $10 per month.", []string{"It costs $5 to $10 per month."}},
		{"sources", "It was finished in 1889. ([toureiffel.paris](https://www.toureiffel.paris/en)) It is tall ([a.example](https://a.example)).", []string{"It was finished in 1889. It is tall."}},
		{"several sources", "The tower is 330 meters tall ([toureiffel.paris](https://www.toureiffel.paris/en/the-monument/key-figures?utm=1.2), [en.wikipedia.org](https://en.wikipedia.org/wiki/Eiffel_Tower_(Paris)); [Britannica](https://www.britannica.com/topic/Eiffel-Tower-Paris-France/history, x)). It opened in 1889 [[1](https://a.example), [2](https://b.example)].",
			[]string{"The tower is 330 meters tall.", "It opened in 1889."}},
		{"numbered sources", "It was finished in 1889.[[1]](https://a.example/x?y=1.2) It is tall [[2]](https://en.wikipedia.org/wiki/Tower_(Paris))[[3]](https://c.example). Go there.",
			[]string{"It was finished in 1889. It is tall.", "Go there."}},
		{"a long list of sources", "Many people live in the city today, more than ever before" + " (" + strings.Repeat("[a.example](https://a.example/a/long/way/to/the/page?of=it, and more), ", 12) + "[b](https://b.example)). They like it.",
			[]string{"Many people live in the city today, more than ever before.", "They like it."}},
		{"a line of sources", "It is tall.\n\nSources: [Eiffel Tower](https://a.example), [b.example](https://b.example)\n- [Tower facts](https://c.example)", []string{"It is tall."}},
		{"plain brackets", "The city (the one in France, not in Texas. Really.) is old. (It was founded early.) Now it is big.",
			[]string{"The city (the one in France, not in Texas. Really.) is old.", "(It was founded early.)", "Now it is big."}},
		{"a bracket that never closes", "Use a (round one here. " + strings.Repeat("This goes on for a while. ", 14) + "The end.", nil},
		{"picture", "![a cat](https://x.example/c.png)\nThere is your cat.", []string{"There is your cat."}},
		{"bold stop", "**That is it.** Next one here.", []string{"That is it.", "Next one here."}},
	} {
		for _, n := range []int{1, 7, 1000} {
			got := said(c.text, n)
			if c.want == nil { // it is cut somewhere, and nothing is lost
				if joined := strings.Join(got, " "); len(got) < 2 || joined != strings.TrimSpace(c.text) {
					t.Errorf("%s in pieces of %d: %q", c.name, n, got)
				}
			} else if !slices.Equal(got, c.want) {
				t.Errorf("%s in pieces of %d:\n got %q\nwant %q", c.name, n, got, c.want)
			}
		}
	}
}

func TestFirstSentenceComesEarly(t *testing.T) {
	var s Sentences
	long := "When you look at the whole history of the city from its founding until the present day, you can see "
	got := s.Add(long)
	if len(got) != 1 || !strings.HasSuffix(got[0], "present day,") {
		t.Fatalf("a long first sentence is not begun at its comma: %q", got)
	}
	if got = s.Add("how it grew, and shrank, and then for a time did hardly anything at all, which is a pity"); len(got) != 0 {
		t.Fatalf("a later one was cut although it is not too long: %q", got)
	}
	if got = said("The Eiffel Tower is about 330 meters tall and it was finished in 1889. It stands in Paris and it is old and many people visit it.", 3); len(got) != 3 || got[0] != "The Eiffel Tower is about 330 meters tall" || got[1] != "and it was finished in 1889." {
		t.Fatalf("a long first sentence is not begun before its second half: %q", got)
	}
	if got = said(strings.Repeat("word ", 200), 50); len(got) < 3 || len(got[0]) > longest+10 {
		t.Fatalf("text without an end was not cut: %d pieces", len(got))
	}
}

func TestUnfinished(t *testing.T) {
	for text, want := range map[string]bool{"I would like to,": true, "And then...": true, "Tell me about Rome.": false, "Tell me about": true, "你好。": false, "": false,
		"I would like to know.": true, "Tell me.": true, "I went to the.": true, "Ich möchte gerne wissen.": true, "Je voudrais savoir.": true, "What do you want to know?": false,
		"Which foods have vitamin A.": false, "Turn the light on.": false, "Do you know what to do.": false, "I acknowledge.": false} {
		if Unfinished(text, true) != want {
			t.Errorf("Unfinished(%q) = %v", text, !want)
		}
	}
	if Unfinished("tell me about rome", false) {
		t.Error("a model that writes no marks makes everything look unfinished")
	}
}
