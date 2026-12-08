package lexer_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wakatime/wakatime-cli/pkg/lexer"

	"github.com/stretchr/testify/assert"
)

func TestPerl6_AnalyseText(t *testing.T) {
	tests := map[string]struct {
		Filepath string
		Expected float32
	}{
		"shebang": {
			Filepath: "testdata/perl6_shebang.pl6",
			Expected: 1.0,
		},
		"v6": {
			Filepath: "testdata/perl6_v6.pl6",
			Expected: 1.0,
		},
		"enum": {
			Filepath: "testdata/perl6_enum.pl6",
			Expected: 0.05,
		},
		"scoped class": {
			Filepath: "testdata/perl6_scoped_class.pl6",
			Expected: 1.0,
		},
		"assignment": {
			Filepath: "testdata/perl6_assign.pl6",
			Expected: 0.4,
		},
		"strip pod": {
			Filepath: "testdata/perl6_pod.pl6",
			Expected: 0.4,
		},
		"block comment": {
			Filepath: "testdata/perl6_block_comment.pl6",
			Expected: 0,
		},
		"nested block comment": {
			Filepath: "testdata/perl6_block_comment_nested.pl6",
			Expected: 0,
		},
		"doubled bracket block comment": {
			Filepath: "testdata/perl6_block_comment_doubled.pl6",
			Expected: 0,
		},
		"declarator block": {
			Filepath: "testdata/perl6_declarator_block.pl6",
			Expected: 0,
		},
		"code after block comment": {
			Filepath: "testdata/perl6_code_after_block_comment.pl6",
			Expected: 1.0,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(test.Filepath)
			assert.NoError(t, err)

			l := lexer.Perl6{}.Lexer()

			assert.Equal(t, test.Expected, l.AnalyseText(string(data)))
		})
	}
}

// A long opening bracket run followed by near-miss runs must not make the
// block comment scan quadratic.
func TestPerl6_AnalyseText_LongBracketRunIsLinear(t *testing.T) {
	const n = 5000

	text := "#`" + strings.Repeat("(", n) + strings.Repeat(strings.Repeat("(", n-1)+"x", 40)

	l := lexer.Perl6{}.Lexer()

	start := time.Now()

	assert.Equal(t, float32(0), l.AnalyseText(text))
	assert.Less(t, time.Since(start), time.Second)
}
