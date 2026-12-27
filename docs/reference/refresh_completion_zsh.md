## refresh completion zsh

Print the completion script for zsh

### Synopsis

Print the completion script for zsh.

Completion must be on in zsh. If it is not, add this line to ~/.zshrc:
"autoload -U compinit; compinit".
Start a new shell after you install the script.

Exit codes:
  0  Done.
  1  An error.

```
refresh completion zsh [flags]
```

### Examples

```
  # Load the script into this session
  source <(refresh completion zsh)

  # Install it for every new session
  refresh completion zsh > "${fpath[1]}/_refresh"
```

### Options

```
  -h, --help[=true|false]              help for zsh
      --no-descriptions[=true|false]   Leave the description of each command and flag out of the completions
```

### Options inherited from parent commands

```
      --kube-context string     Kubeconfig context, trusted even when its server is not the cluster endpoint (default: the context whose server is the cluster endpoint; for the cluster of a read command, the current context)
      --kubeconfig string       Kubeconfig file (default: $KUBECONFIG, then ~/.kube/config)
      --log-level string        Log level: debug, info, warn, error (env: REFRESH_LOG_LEVEL) (default "warn")
      --max-concurrency int     Limit for AWS requests in flight in one region (env: REFRESH_MAX_CONCURRENCY) (default 32)
      --no-color[=true|false]   Disable color (env: NO_COLOR)
      --profile string          AWS shared-config profile (env: AWS_PROFILE)
  -r, --region strings          AWS region; a command that sweeps regions takes several, repeated or separated by commas (env for a sweep with -A: REFRESH_EKS_REGIONS)
  -t, --timeout duration        Budget for the API calls of a read; in a changing command, for the reads and the requests outside a wait; with --watch, for each refresh; 0 means no limit (env: REFRESH_TIMEOUT) (default 1m0s)
      --timings[=true|false]    Print elapsed time and AWS call statistics to stderr on exit
      --verbose[=true|false]    Same as --log-level debug
```

### SEE ALSO

* [refresh completion](refresh_completion.md)	 - Print a shell completion script


<!-- refresh gen-docs -->
