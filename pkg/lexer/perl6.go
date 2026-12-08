package lexer

import (
	"regexp"
	"strings"

	"github.com/wakatime/wakatime-cli/pkg/heartbeat"
	"github.com/wakatime/wakatime-cli/pkg/shebang"

	"github.com/alecthomas/chroma/v2"
)

var (
	perl6AnalyserDecl      = regexp.MustCompile(`(?:my|our|has)\s+(?:['\w:-]+\s+)?[$@%&(]`)
	perl6AnalyserDeclScope = regexp.MustCompile(`^\s*(?:(?P<scope>my|our)\s+)?(?:module|class|role|enum|grammar)`)
	perl6AnalyserOperator  = regexp.MustCompile(`#.*`)
	perl6AnalyserShell     = regexp.MustCompile(`^\s*$`)
	perl6AnalyserV6        = regexp.MustCompile(`^\s*(?:use\s+)?v6(?:\.\d(?:\.\d)?)?;`)
	perl6BeginPodRe        = regexp.MustCompile(`^=\w+`)
	perl6EndPodRe          = regexp.MustCompile(`^=(?:end|cut)`)
)

// Perl6 lexer.
type Perl6 struct{}

// Lexer returns the lexer.
func (l Perl6) Lexer() chroma.Lexer {
	lexer := chroma.MustNewLexer(
		&chroma.Config{
			Name:    l.Name(),
			Aliases: []string{"perl6", "pl6", "raku"},
			Filenames: []string{"*.pl", "*.pm", "*.nqp", "*.p6", "*.6pl", "*.p6l", "*.pl6",
				"*.6pm", "*.p6m", "*.pm6", "*.t", "*.raku", "*.rakumod", "*.rakutest", "*.rakudoc"},
			MimeTypes: []string{"text/x-perl6", "application/x-perl6"},
		},
		func() chroma.Rules {
			return chroma.Rules{
				"root": {},
			}
		},
	)

	lexer.SetAnalyser(func(text string) float32 {
		if matched, _ := shebang.MatchString(text, "perl6|rakudo|niecza|pugs"); matched {
			return 1.0
		}

		var (
			result      float32
			hasPerlDecl bool
		)

		// Code inside block comments must not drive detection.
		text = perl6StripBlockComments(text)

		// Check for my/our/has declarations.
		if perl6AnalyserDecl.MatchString(text) {
			result = 0.8
			hasPerlDecl = true
		}

		lines := perl6StripPod(text)

		for _, line := range lines {
			line = perl6AnalyserOperator.ReplaceAllLiteralString(line, "")

			if perl6AnalyserShell.MatchString(line) {
				continue
			}

			// Match v6; use v6; use v6.0; use v6.0.0.
			if perl6AnalyserV6.MatchString(line) {
				return 1.0
			}

			// Match class, module, role, enum, grammar declarations.
			classDecl := perl6AnalyserDeclScope.FindStringSubmatch(line)
			if len(classDecl) > 0 {
				if hasPerlDecl || perl6GetSubgroups(classDecl)["scope"] != "" {
					return 1.0
				}

				result = 0.05

				continue
			}

			break
		}

		if strings.Contains(text, ":=") {
			// Same logic as Perl lexer.
			result /= 2
		}

		return result
	})

	return lexer
}

// perl6StripBlockComments removes embedded comments (#`( ... )) and
// declarator blocks (#|( ... ), #=( ... )). The opening bracket may be
// repeated (#`{{ ... }}), and the same bracket sequence nests inside. Line
// breaks inside a comment are kept so the remaining lines stay in place.
func perl6StripBlockComments(text string) string {
	var (
		b  strings.Builder
		rs = []rune(text)
	)

	for i := 0; i < len(rs); {
		end, ok := perl6BlockCommentEnd(rs, i)
		if !ok {
			b.WriteRune(rs[i])
			i++

			continue
		}

		for _, r := range rs[i:end] {
			if r == '\n' {
				b.WriteRune(r)
			}
		}

		i = end
	}

	return b.String()
}

// perl6BlockCommentEnd returns the index after the block comment starting at
// rs[i], if one starts there. An unclosed comment runs to the end of the text.
func perl6BlockCommentEnd(rs []rune, i int) (int, bool) {
	if i+2 >= len(rs) || rs[i] != '#' || !strings.ContainsRune("`|=", rs[i+1]) {
		return 0, false
	}

	open := rs[i+2]

	closing, ok := perl6ClosingBracket(open)
	if !ok {
		return 0, false
	}

	n := bracketRun(rs, i+2, open)
	depth := 1

	// Walk whole runs of the same bracket so the scan stays linear: a run of k
	// brackets holds k/n complete n-bracket sequences.
	for j := i + 2 + n; j < len(rs); {
		switch rs[j] {
		case open:
			k := bracketRun(rs, j, open)
			depth += k / n
			j += k
		case closing:
			k := bracketRun(rs, j, closing)
			if steps := k / n; steps >= depth {
				return j + depth*n, true
			}

			depth -= k / n
			j += k
		default:
			j++
		}
	}

	return len(rs), true
}

// bracketRun returns how many times r repeats from rs[i].
func bracketRun(rs []rune, i int, r rune) int {
	k := 0
	for i+k < len(rs) && rs[i+k] == r {
		k++
	}

	return k
}

func perl6ClosingBracket(open rune) (rune, bool) {
	switch open {
	case '(':
		return ')', true
	case '[':
		return ']', true
	case '{':
		return '}', true
	case '<':
		return '>', true
	case '«':
		return '»', true
	default:
		return 0, false
	}
}

func perl6StripPod(text string) []string {
	var (
		inPod         bool
		strippedLines []string
	)

	lines := strings.Split(text, "\n")

	for _, line := range lines {
		if perl6EndPodRe.MatchString(line) {
			inPod = false
			continue
		}

		if perl6BeginPodRe.MatchString(line) {
			inPod = true
			continue
		}

		if !inPod {
			strippedLines = append(strippedLines, line)
		}
	}

	return strippedLines
}

func perl6GetSubgroups(match []string) map[string]string {
	groups := make(map[string]string)

	for i, name := range perl6AnalyserDeclScope.SubexpNames() {
		if i > 0 && i < len(match) {
			groups[name] = match[i]
		}
	}

	return groups
}

// Name returns the name of the lexer.
func (Perl6) Name() string {
	return heartbeat.LanguagePerl6.StringChroma()
}
