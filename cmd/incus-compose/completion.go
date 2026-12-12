package main

import (
	"bytes"
	"context"
	"fmt"

	"github.com/urfave/cli/v3"
)

// configureCompletionCommand appends to the bash, zsh and fish scripts a
// rule that completes --project-directory and --file natively: the request
// the scripts send drops the word being completed, so the CLI could not
// expand ~ or variables in it.
func configureCompletionCommand(cmd *cli.Command) {
	for _, shell := range cmd.Commands {
		switch shell.Name {
		case "bash":
			shell.Action = scriptTailAction(shell.Action, bashScriptTail)
		case "zsh":
			shell.Action = scriptTailAction(shell.Action, zshScriptTail)
		case "fish":
			shell.Action = scriptTailAction(shell.Action, fishScriptTail)
		}
	}
}

// scriptTailAction runs the stock action and appends to what it printed,
// with the root command's name in the tail.
func scriptTailAction(action cli.ActionFunc, tail string) cli.ActionFunc {
	return func(ctx context.Context, shellCmd *cli.Command) error {
		buf := bytes.Buffer{}

		root := shellCmd.Root()
		orig := root.Writer
		root.Writer = &buf

		err := action(ctx, shellCmd)

		root.Writer = orig
		if err != nil {
			return err
		}

		_, err = fmt.Fprintf(orig, "%s%s", buf.String(), fmt.Sprintf(tail, root.Name))

		return err
	}
}

const bashScriptTail = `
# --project-directory and --file take a path the request cannot carry: the
# word being completed is dropped, so the shell completes it natively.
eval "$(declare -f __%[1]s_bash_autocomplete | sed '1s/.*/__%[1]s_bash_autocomplete_cli ()/')"

__%[1]s_bash_autocomplete() {
  local prev="${COMP_WORDS[COMP_CWORD-1]}"
  case "${prev}" in
  -P|--project-directory)
    __%[1]s_init_completion -n "=:" || return
    if declare -F _filedir >/dev/null; then
      _filedir -d
    else
      COMPREPLY=($(compgen -d -- "${COMP_WORDS[COMP_CWORD]}"))
    fi
    return
    ;;
  -f|--file)
    __%[1]s_init_completion -n "=:" || return
    if declare -F _filedir >/dev/null; then
      _filedir
    else
      COMPREPLY=($(compgen -f -- "${COMP_WORDS[COMP_CWORD]}"))
    fi
    return
    ;;
  esac

  __%[1]s_bash_autocomplete_cli
}
`

const zshScriptTail = `
# --project-directory and --file take a path the request cannot carry: the
# word being completed is dropped, so the shell completes it natively.
eval "$(functions _%[1]s | sed '1s/.*/_%[1]s_cli () {/')"

_%[1]s() {
	local prev="${words[-2]}"
	case "${prev}" in
	-P|--project-directory)
		_files -/
		return
		;;
	-f|--file)
		_files
		return
		;;
	esac

	_%[1]s_cli
}
`

const fishScriptTail = `
# --project-directory and --file take a path the request cannot carry: the
# word being completed is dropped, so the shell completes it natively.
complete -c %[1]s -s P -x -a '(__fish_complete_directories)'
complete -c %[1]s -l project-directory -x -a '(__fish_complete_directories)'
complete -c %[1]s -s f -x -a '(__fish_complete_suffix)'
complete -c %[1]s -l file -x -a '(__fish_complete_suffix)'
`
