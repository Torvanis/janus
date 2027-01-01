package voice

import (
	"slices"
	"strings"
	"testing"
	"unicode"
)

// What is read aloud keeps the numbers, signs and lists of the text, and stops
// where the eye would.
func TestSentencesKeepNumbersSignsAndLists(t *testing.T) {
	for _, c := range []struct {
		name, text string
		want       []string
	}{
		{"sums", "5*3 = 15 is right. The answer is 5*3*2 here. Take 5 * 3, or 2**10 of them. Now (2+1)*3 it is.",
			[]string{"5 × 3 = 15 is right.", "The answer is 5 × 3 × 2 here.", "Take 5 × 3, or 2^10 of them.", "Now (2+1) × 3 it is."}},
		{"stars that are marks", "**Step 5** 3 things to do. *5* 3 of them are easy.", []string{"Step 5 3 things to do.", "5 3 of them are easy."}},
		{"lists of numbers", "The array is [1, 2, 3] in order. Then x = [4] is one. In [2024] there were many. Sort [3, 1, 2] now. The result is [1, 2].",
			[]string{"The array is 1, 2, 3 in order.", "Then x = 4 is one.", "In 2024 there were many.", "Sort 3, 1, 2 now.", "The result is 1, 2."}},
		{"lists of lists", "A matrix [[1, 2], [3, 4]] has two rows.", []string{"A matrix 1, 2, 3, 4 has two rows."}},
		{"numbers of sources", "It is 21 degrees [1] in Rome. It is tall [1, 2]. It is old.[3] See the note [^4] for more.",
			[]string{"It is 21 degrees in Rome.", "It is tall.", "It is old. See the note for more."}},
		{"prices", "Send $10_USD and then $20 more. It costs $2B today. From $5-$10_000 it is cheap.",
			[]string{"Send $10_USD and then $20 more.", "It costs $2B today.", "From $5-$10_000 it is cheap."}},
		{"a sum that is no price", "The sum of both is $2B$ here. So $A = 2B$ and $x = 5$ hold. It has about $10^6$ parts.",
			[]string{"The sum of both is 2 B here.", "So A = 2 B and x = 5 hold.", "It has about 10^6 parts."}},
		{"signs", "It is -5 to +7 degrees. And 50% ≥ 3 − 2 is so. If a <b and c> d then a < b.",
			[]string{"It is -5 to +7 degrees.", "And 50% ≥ 3 − 2 is so.", "If a <b and c> d then a < b."}},
		{"short lines", "# Rome\n\nRome is the capital of Italy.\n\nBuy:\n\n- Milk\n- Eggs\n- Bread\n- Salt\n- Tea\n",
			[]string{"Rome. Rome is the capital of Italy.", "Buy: Milk", "Eggs. Bread", "Salt. Tea"}},
		{"a fence in a fence", "Write this:\n\n````markdown\n# Title\n```python\nprint('inner code')\n```\nmore\n````\n\nThat is all of it.",
			[]string{"Write this:", "That is all of it."}},
		{"price ranges", "Where to eat:\n\n$$ Trattoria Roma, near the river.\n\n$$$ means expensive.\n\nBook a table early.",
			[]string{"Where to eat:", "$$ Trattoria Roma, near the river.", "$$$ means expensive.", "Book a table early."}},
		{"a formula on its line", "The area is this:\n\n$$A = \\pi r^2$$\n\n$$x = 5\n+ y$$\n\nThat is all of it.", []string{"The area is this:", "That is all of it."}},
		{"a formula that never ends", "The area is this:\n$$\nA = 5\n\nThat is all of it.", []string{"The area is this:", "That is all of it."}},
		{"line breaks", "Line one<br>line two<br/>and <b>bold</b>text with H<sub>2</sub>O.", []string{"Line one line two and boldtext with H2O."}},
	} {
		for _, n := range []int{1, 7, 1000} {
			if got := said(c.text, n); !slices.Equal(got, c.want) {
				t.Errorf("%s in pieces of %d:\n got %q\nwant %q", c.name, n, got, c.want)
			}
		}
	}
}

func TestWords(t *testing.T) {
	for text, want := range map[string][]string{
		"Rome is old.":  {"Rome ", "is ", "old."},
		" It is.":       {" ", "It ", "is."},
		"":              nil,
		"罗马很老，对吧。":      {"罗马很", "老，对吧。"},
		"Rome 罗马很老了 is": {"Rome ", "罗马很", "老了 ", "is"},
	} {
		if got := Words(text); !slices.Equal(got, want) {
			t.Errorf("Words(%q) = %q, want %q", text, got, want)
		}
	}
	const thai = "กรุงโรมเป็นเมืองหลวงของประเทศอิตาลี"
	got := Words(thai)
	if strings.Join(got, "") != thai || len(got) < 5 {
		t.Errorf("Words(%q) = %q", thai, got)
	}
	for _, w := range got {
		if unicode.IsMark([]rune(w)[0]) {
			t.Errorf("%q cuts a letter from its mark", got)
		}
	}
	if Length("Rome") != 4 || Length("罗马") != 6 {
		t.Error("a Chinese letter takes as long to say as three")
	}
}
