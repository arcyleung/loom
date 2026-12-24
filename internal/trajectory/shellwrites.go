package trajectory

import (
	"path"
	"regexp"
	"strings"
)

// shellWrites lists the files a shell command writes in ways that are
// visible in the command text: output redirections (> >> &> 2>), tee,
// sed -i, cp/mv/install destinations and touch. Writes made by programs the
// command runs (a python script calling write_text, a build tool) are not
// visible and are not listed; the checker treats those as unobservable.
//
// Paths are resolved through cd commands earlier in the same command; a
// relative result stays relative to the turn's cwd. After a cd the parser
// cannot follow (cd -, cd $VAR), relative paths are dropped. Heredoc bodies
// are skipped. This is a heuristic over command text, not a shell.
func shellWrites(command string) []string {
	var out []string
	seen := map[string]bool{}
	dir, dirKnown := "", true
	add := func(p string) {
		if p == "" || strings.ContainsAny(p, "$`*?[{~") || strings.HasPrefix(p, "/dev/") || strings.HasPrefix(p, "/proc/") || p == "-" {
			return
		}
		if !path.IsAbs(p) {
			if !dirKnown {
				return
			}
			if dir != "" {
				p = path.Join(dir, p)
			}
		}
		p = path.Clean(p)
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, cmd := range shellCommands(stripHeredocs(command)) {
		args, redirs := splitRedirects(cmd)
		for _, r := range redirs {
			add(r)
		}
		if len(args) == 0 {
			continue
		}
		// Skip leading VAR=value assignments and common wrappers.
		for len(args) > 0 && (envAssign.MatchString(args[0]) || args[0] == "sudo" || args[0] == "env" || args[0] == "command" || args[0] == "exec" || args[0] == "time") {
			args = args[1:]
		}
		if len(args) == 0 {
			continue
		}
		name, rest := path.Base(args[0]), args[1:]
		switch name {
		case "cd", "pushd":
			switch {
			case len(rest) == 0 || rest[0] == "-" || strings.ContainsAny(rest[0], "$`~*"):
				dir, dirKnown = "", false
			case path.IsAbs(rest[0]):
				dir, dirKnown = path.Clean(rest[0]), true
			case dirKnown:
				dir = path.Join(dir, rest[0])
			}
		case "tee":
			for _, a := range rest {
				if !strings.HasPrefix(a, "-") {
					add(a)
				}
			}
		case "touch":
			for _, a := range rest {
				if !strings.HasPrefix(a, "-") {
					add(a)
				}
			}
		case "sed", "gsed":
			for _, f := range sedInPlaceFiles(rest) {
				add(f)
			}
		case "cp", "mv", "install":
			if dst := copyDest(rest); dst != "" {
				add(dst)
			}
		}
	}
	return out
}

var (
	envAssign   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	heredocOpen = regexp.MustCompile(`<<-?\s*(?:'([^']+)'|"([^"]+)"|\\?([A-Za-z_][A-Za-z0-9_]*))`)
)

// stripHeredocs removes heredoc bodies, keeping the lines that open them.
func stripHeredocs(s string) string {
	lines := strings.Split(s, "\n")
	var b strings.Builder
	for i := 0; i < len(lines); i++ {
		b.WriteString(lines[i])
		b.WriteByte('\n')
		var delims []string
		line := lines[i]
		for _, m := range heredocOpen.FindAllStringSubmatchIndex(line, -1) {
			if m[0] > 0 && line[m[0]-1] == '<' {
				continue // <<< is a herestring
			}
			d := ""
			for g := 2; g < 8; g += 2 {
				if m[g] >= 0 {
					d = line[m[g]:m[g+1]]
				}
			}
			delims = append(delims, d)
		}
		for _, d := range delims {
			for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != d {
				i++
			}
			i++ // the delimiter line
		}
	}
	return b.String()
}

// shellCommands splits a command into simple commands (at ; && || | & and
// newlines, outside quotes) and tokenizes each into words and redirection
// operators.
func shellCommands(s string) [][]string {
	var cmds [][]string
	var cur []string
	var word strings.Builder
	inWord := false
	flushWord := func() {
		if inWord {
			cur = append(cur, word.String())
			word.Reset()
			inWord = false
		}
	}
	flushCmd := func() {
		flushWord()
		if len(cur) > 0 {
			cmds = append(cmds, cur)
			cur = nil
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'':
			j := strings.IndexByte(s[i+1:], '\'')
			if j < 0 {
				j = len(s) - i - 1
			}
			word.WriteString(s[i+1 : i+1+j])
			inWord = true
			i += j + 1
		case c == '"':
			i++
			for ; i < len(s) && s[i] != '"'; i++ {
				if s[i] == '\\' && i+1 < len(s) {
					i++
				}
				word.WriteByte(s[i])
			}
			inWord = true
		case c == '\\' && i+1 < len(s):
			if s[i+1] != '\n' {
				word.WriteByte(s[i+1])
				inWord = true
			}
			i++
		case c == '#' && !inWord:
			for i < len(s) && s[i] != '\n' {
				i++
			}
			flushCmd()
		case c == ';' || c == '\n' || c == '|' || c == '&' || c == '(' || c == ')':
			// &> and >& are redirections, not separators.
			if c == '&' && i+1 < len(s) && s[i+1] == '>' {
				flushWord()
				op := "&>"
				i++
				if i+1 < len(s) && s[i+1] == '>' {
					op, i = "&>>", i+1
				}
				cur = append(cur, op)
				continue
			}
			flushCmd()
			if (c == '|' || c == '&') && i+1 < len(s) && s[i+1] == c {
				i++
			}
		case c == '>' || c == '<':
			// A preceding fd number (2>) belongs to the operator.
			fd := ""
			if inWord && (word.String() == "1" || word.String() == "2") {
				fd = word.String()
				word.Reset()
				inWord = false
			}
			flushWord()
			op := fd + string(c)
			for i+1 < len(s) && (s[i+1] == '>' || s[i+1] == '<' || s[i+1] == '|' || (s[i+1] == '&' && c == '>')) {
				i++
				op += string(s[i])
			}
			cur = append(cur, op)
		case c == ' ' || c == '\t' || c == '\r':
			flushWord()
		default:
			word.WriteByte(c)
			inWord = true
		}
	}
	flushCmd()
	return cmds
}

// splitRedirects separates a simple command into its words and the files its
// output redirections write.
func splitRedirects(tokens []string) (args, writes []string) {
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		switch t {
		case ">", ">>", ">|", "1>", "1>>", "2>", "2>>", "&>", "&>>":
			if i+1 < len(tokens) {
				i++
				writes = append(writes, tokens[i])
			}
		case "<", "<<", "<<<", "<<-", ">&", "2>&", "1>&", "<>", "<&":
			if i+1 < len(tokens) {
				i++ // input, heredoc delimiter or fd duplication target
			}
		default:
			if strings.HasPrefix(t, ">") || strings.HasPrefix(t, "<") || strings.HasPrefix(t, "2>") || strings.HasPrefix(t, "&>") {
				continue
			}
			args = append(args, t)
		}
	}
	return args, writes
}

// sedInPlaceFiles returns the files of a sed -i invocation (none without -i).
func sedInPlaceFiles(args []string) []string {
	inPlace, scriptGiven := false, false
	var operands []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			operands = append(operands, args[i+1:]...)
			i = len(args)
		case a == "-e" || a == "--expression" || a == "-f" || a == "--file":
			scriptGiven = true
			i++
		case strings.HasPrefix(a, "--expression=") || strings.HasPrefix(a, "--file="):
			scriptGiven = true
		case a == "--in-place" || strings.HasPrefix(a, "--in-place="):
			inPlace = true
		case strings.HasPrefix(a, "--"):
		case strings.HasPrefix(a, "-") && len(a) > 1:
			flags := a[1:]
			if j := strings.IndexByte(flags, 'i'); j >= 0 {
				inPlace = true
				flags = flags[:j] // anything after i is the backup suffix
			}
			if strings.ContainsAny(flags, "ef") {
				scriptGiven = true
				i++
			}
		default:
			operands = append(operands, a)
		}
	}
	if !inPlace {
		return nil
	}
	if !scriptGiven && len(operands) > 0 {
		operands = operands[1:]
	}
	return operands
}

// copyDest is the destination of cp/mv/install, when it is a single operand.
func copyDest(args []string) string {
	var operands []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-t" || a == "--target-directory":
			return "" // destination directory: the file names are not known
		case strings.HasPrefix(a, "--target-directory="):
			return ""
		case a == "-m" || a == "-o" || a == "-g" || a == "-S" || a == "--suffix":
			i++ // install/cp option arguments
		case strings.HasPrefix(a, "-") && a != "-":
		default:
			operands = append(operands, a)
		}
	}
	if len(operands) < 2 {
		return ""
	}
	dst := operands[len(operands)-1]
	if strings.HasSuffix(dst, "/") || dst == "." || dst == ".." {
		return "" // into a directory
	}
	return dst
}
