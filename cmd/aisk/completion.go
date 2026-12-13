package main

import (
	"fmt"
	"strings"

	"github.com/nizarcan/aisk/internal/provider"
)

func (a *app) completion(args []string) error {
	if len(args) != 1 {
		return usagef("completion needs one shell: bash, zsh, or fish")
	}
	providers := strings.Join(provider.IDs(), " ")
	switch strings.ToLower(args[0]) {
	case "bash":
		fmt.Fprintf(a.stdout, bashCompletion, providers)
		return nil
	case "zsh":
		fmt.Fprintf(a.stdout, zshCompletion, providers)
		return nil
	case "fish":
		fmt.Fprintf(a.stdout, fishCompletion, providers)
		return nil
	default:
		return usagef("unsupported shell %q (want bash, zsh, or fish)", args[0])
	}
}

const bashCompletion = `# bash completion for aisk
_aisk() {
  local cur prev cmd
  COMPREPLY=()
  cur="${COMP_WORDS[COMP_CWORD]}"
  prev="${COMP_WORDS[COMP_CWORD-1]}"
  cmd="${COMP_WORDS[1]}"

  if [[ $COMP_CWORD -eq 1 ]]; then
    COMPREPLY=( $(compgen -W "login accounts status ping pause resume remove rename doctor run completion version help" -- "$cur") )
    return 0
  fi

  case "$prev" in
    -p|--provider)
      COMPREPLY=( $(compgen -W "%s" -- "$cur") )
      return 0
      ;;
    --config|--config-dir|--cli|--usage-token-file)
      COMPREPLY=( $(compgen -f -- "$cur") )
      return 0
      ;;
  esac

  case "$cmd" in
    login)
      COMPREPLY=( $(compgen -W "-p --provider -n --name --adopt --config-dir --model --cli --usage-token-file" -- "$cur") )
      ;;
    accounts)
      COMPREPLY=( $(compgen -W "--json" -- "$cur") )
      ;;
    status)
      COMPREPLY=( $(compgen -W "--no-probe --json $(aisk accounts --json 2>/dev/null | sed -n 's/.*"id": *"\([^"]*\)".*/\1/p')" -- "$cur") )
      ;;
    ping)
      COMPREPLY=( $(compgen -W "--force --dry-run $(aisk accounts --json 2>/dev/null | sed -n 's/.*"id": *"\([^"]*\)".*/\1/p')" -- "$cur") )
      ;;
    pause|resume|rename)
      COMPREPLY=( $(compgen -W "$(aisk accounts --json 2>/dev/null | sed -n 's/.*"id": *"\([^"]*\)".*/\1/p')" -- "$cur") )
      ;;
    remove|rm)
      COMPREPLY=( $(compgen -W "--purge $(aisk accounts --json 2>/dev/null | sed -n 's/.*"id": *"\([^"]*\)".*/\1/p')" -- "$cur") )
      ;;
    doctor)
      COMPREPLY=( $(compgen -W "--json $(aisk accounts --json 2>/dev/null | sed -n 's/.*"id": *"\([^"]*\)".*/\1/p')" -- "$cur") )
      ;;
    run|daemon)
      COMPREPLY=( $(compgen -W "--http -p --port --host --live-usage" -- "$cur") )
      ;;
    completion)
      COMPREPLY=( $(compgen -W "bash zsh fish" -- "$cur") )
      ;;
  esac
}
complete -F _aisk aisk
`

const zshCompletion = `#compdef aisk
_aisk_accounts() {
  local -a accts
  accts=(${(f)"$(aisk accounts --json 2>/dev/null | sed -n 's/.*"id": *"\([^"]*\)".*/\1/p')"})
  _describe 'account' accts
}

_aisk() {
  local -a commands
  commands=(
    'login:Add or re-authenticate an account'
    'accounts:List registered accounts'
    'status:Show live usage and state'
    'ping:Run one check/ping cycle now'
    'pause:Pause automatic pinging for an account'
    'resume:Resume automatic pinging for an account'
    'remove:Remove an account'
    'rename:Rename an account within its provider'
    'doctor:Check CLI, login, and usage endpoint'
    'run:Run the keepalive daemon'
    'completion:Print shell completion script'
    'version:Print aisk version'
  )

  if (( CURRENT == 2 )); then
    _describe 'command' commands
    return
  fi

  case "$words[2]" in
    login)
      _arguments \
        '(-p --provider)'{-p,--provider}'[provider]:provider:(%s)' \
        '(-n --name)'{-n,--name}'[account name]:name:' \
        '--adopt[use existing CLI login]' \
        '--config-dir[adopted config directory]:dir:_files -/' \
        '--model[override ping model]:model:' \
        '--cli[override CLI binary]:file:_files' \
        '--usage-token-file[usage token file]:file:_files'
      ;;
    accounts)
      _arguments '--json[output JSON]'
      ;;
    status)
      _arguments '--no-probe[show stored state only]' '--json[output JSON]' '*:account:_aisk_accounts'
      ;;
    ping)
      _arguments '--force[ping even while a window is running]' '--dry-run[evaluate without pinging]' '1:account:_aisk_accounts'
      ;;
    pause|resume)
      _arguments '1:account:_aisk_accounts'
      ;;
    remove|rm)
      _arguments '--purge[delete managed login, secrets, and state]' '1:account:_aisk_accounts'
      ;;
    rename|mv)
      _arguments '1:account:_aisk_accounts' '2:new-name:'
      ;;
    doctor)
      _arguments '--json[output JSON]' '*:account:_aisk_accounts'
      ;;
    run|daemon)
      _arguments '--http[enable HTTP status server]' '(-p --port)'{-p,--port}'[HTTP port]:port:' '--host[HTTP bind host]:host:' '--live-usage[enable /usage endpoint]'
      ;;
    completion)
      _arguments '1:shell:(bash zsh fish)'
      ;;
  esac
}
compdef _aisk aisk
`

const fishCompletion = `# fish completion for aisk
function __aisk_accounts
  aisk accounts --json 2>/dev/null | sed -n 's/.*"id": *"\([^"]*\)".*/\1/p'
end

complete -c aisk -f
complete -c aisk -n __fish_use_subcommand -a "login accounts status ping pause resume remove rename doctor run completion version"
complete -c aisk -n "__fish_seen_subcommand_from login" -s p -l provider -xa "%s"
complete -c aisk -n "__fish_seen_subcommand_from login" -s n -l name -x
complete -c aisk -n "__fish_seen_subcommand_from login" -l adopt -d "Use existing CLI login"
complete -c aisk -n "__fish_seen_subcommand_from login" -l config-dir -r -F
complete -c aisk -n "__fish_seen_subcommand_from login" -l model -x
complete -c aisk -n "__fish_seen_subcommand_from login" -l cli -r -F
complete -c aisk -n "__fish_seen_subcommand_from login" -l usage-token-file -r -F
complete -c aisk -n "__fish_seen_subcommand_from accounts" -l json -d "Output JSON"
complete -c aisk -n "__fish_seen_subcommand_from status" -l no-probe -d "Stored state only"
complete -c aisk -n "__fish_seen_subcommand_from status" -l json -d "Output JSON"
complete -c aisk -n "__fish_seen_subcommand_from status" -a "(__aisk_accounts)"
complete -c aisk -n "__fish_seen_subcommand_from ping" -l force -d "Ping even while active"
complete -c aisk -n "__fish_seen_subcommand_from ping" -l dry-run -d "Evaluate without pinging"
complete -c aisk -n "__fish_seen_subcommand_from ping" -a "(__aisk_accounts)"
complete -c aisk -n "__fish_seen_subcommand_from pause resume rename mv" -a "(__aisk_accounts)"
complete -c aisk -n "__fish_seen_subcommand_from remove rm" -l purge -d "Delete managed login, secrets, and state"
complete -c aisk -n "__fish_seen_subcommand_from remove rm" -a "(__aisk_accounts)"
complete -c aisk -n "__fish_seen_subcommand_from doctor" -l json -d "Output JSON"
complete -c aisk -n "__fish_seen_subcommand_from doctor" -a "(__aisk_accounts)"
complete -c aisk -n "__fish_seen_subcommand_from run daemon" -l http -d "Serve HTTP status API"
complete -c aisk -n "__fish_seen_subcommand_from run daemon" -s p -l port -x
complete -c aisk -n "__fish_seen_subcommand_from run daemon" -l host -x
complete -c aisk -n "__fish_seen_subcommand_from run daemon" -l live-usage -d "Enable /usage endpoint"
complete -c aisk -n "__fish_seen_subcommand_from completion" -a "bash zsh fish"
`
