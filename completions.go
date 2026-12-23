package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
)

type completionFlag struct {
	name  string
	usage string
}

// collectFlags reads every registered flag so completions stay in sync with
// the flag set automatically.
func collectFlags(flags *flag.FlagSet) []completionFlag {
	var out []completionFlag
	flags.VisitAll(func(f *flag.Flag) {
		out = append(out, completionFlag{name: f.Name, usage: f.Usage})
	})
	return out
}

func writeCompletions(w io.Writer, shell string, flags *flag.FlagSet) error {
	infos := collectFlags(flags)
	switch shell {
	case "bash":
		return writeBashCompletions(w, infos)
	case "zsh":
		return writeZshCompletions(w, infos)
	case "fish":
		return writeFishCompletions(w, infos)
	default:
		return fmt.Errorf("unsupported shell %q: want bash, zsh, or fish", shell)
	}
}

func writeBashCompletions(w io.Writer, infos []completionFlag) error {
	names := make([]string, 0, len(infos))
	for _, info := range infos {
		names = append(names, "--"+info.name)
	}
	script := fmt.Sprintf(`# bash completion for vibe-usage
_vibe_usage_complete() {
    local cur prev flags
    cur="${COMP_WORDS[COMP_CWORD]}"
    prev="${COMP_WORDS[COMP_CWORD-1]}"
    flags="%s"
    case "$prev" in
        --vibe-home|--prices|--state|--project)
            COMPREPLY=( $(compgen -f -- "$cur") )
            return 0
            ;;
        --completions)
            COMPREPLY=( $(compgen -W "bash zsh fish" -- "$cur") )
            return 0
            ;;
    esac
    if [[ "$cur" == -* ]]; then
        COMPREPLY=( $(compgen -W "$flags" -- "$cur") )
    fi
}
complete -F _vibe_usage_complete vibe-usage
`, strings.Join(names, " "))
	_, err := fmt.Fprint(w, script)
	return err
}

// zshSanitize removes characters that would break an _arguments spec.
func zshSanitize(s string) string {
	return strings.NewReplacer(":", "-", "[", "(", "]", ")", "'", "", "\"", "").Replace(s)
}

func writeZshCompletions(w io.Writer, infos []completionFlag) error {
	var b strings.Builder
	b.WriteString("#compdef vibe-usage\n\n_vibe_usage() {\n    _arguments \\\n")
	for i, info := range infos {
		var line string
		if info.name == "completions" {
			line = "        '--completions[print a shell completion script]:shell:(bash zsh fish)'"
		} else {
			line = fmt.Sprintf("        '--%s[%s]'", info.name, zshSanitize(info.usage))
		}
		if i < len(infos)-1 {
			line += " \\"
		}
		b.WriteString(line + "\n")
	}
	b.WriteString("}\n\n_vibe_usage \"$@\"\n")
	_, err := fmt.Fprint(w, b.String())
	return err
}

func writeFishCompletions(w io.Writer, infos []completionFlag) error {
	var b strings.Builder
	b.WriteString("# fish completion for vibe-usage\n")
	for _, info := range infos {
		desc := strings.ReplaceAll(info.usage, "'", "")
		b.WriteString(fmt.Sprintf("complete -c vibe-usage -l %s -d '%s'\n", info.name, desc))
	}
	b.WriteString("complete -c vibe-usage -l completions -xa 'bash zsh fish'\n")
	_, err := fmt.Fprint(w, b.String())
	return err
}
