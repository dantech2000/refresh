## refresh addon update

Update add-ons of a cluster

### Synopsis

Update EKS add-ons to the latest version that the cluster can run, or one
add-on to the version of --version. Names are exact.

With --all, every installed add-on is updated, one after another in
dependency order: vpc-cni before coredns and kube-proxy, and those before
the storage drivers. Named add-ons run in the order given. An add-on whose
dependency ran before it and did not end clean is not updated; the others
go on. Clean means skipped, or updated and verified healthy: a dependency
that failed, timed out, was already changing, is not healthy after its
update, or could not be read after it stops its dependents. --no-wait is
refused when an add-on to update depends on one that comes before it.

Before any change the command reads the whole cluster. It refuses while
the cluster or anything else in it is changing. An add-on that is DEGRADED,
or whose last change failed, is updated to repair it, after a question. An
add-on that is already at its target is left alone, and so is one that is
already changing, unless it is changing to the version this run wants: the
command then waits for that update and sends none.

The command asks once before it starts. --yes skips the question, and is
required with -o json|yaml and without a terminal. It waits for each
update, for --wait-timeout each; --no-wait returns once AWS accepted them.

The cluster comes from -c/--cluster, then REFRESH_CLUSTER, then the active
refresh context. It never comes from the kubeconfig.

Exit codes:
  0  Done, or nothing to do.
  1  An error, a question answered no, or an interrupt.
     Every update that was sent failed.
  2  With --dry-run only: a real run would ask about warnings.
  3  Blocked: the cluster is busy, every target is already changing, a
     gate stops the change, or --require-healthy and a warning. Nothing
     changed, or nothing more when the gate stops a later step.
  4  Incomplete: a target was already changing beside targets that
     changed, a wait timed out, or something could not be read.
     An add-on failed and another was updated.
  5  An add-on was updated and is not healthy.

```
refresh addon update [addon...] [flags]
```

### Examples

```
  # Update one add-on to the latest version
  refresh addon update vpc-cni -c prod

  # See what would change
  refresh addon update --all -c prod --dry-run

  # Update every add-on but one, without a prompt
  refresh addon update --all --skip-addon coredns -c prod --yes

  # Move one add-on to a version, and do not wait for it
  refresh addon update coredns --version v1.11.4-eksbuild.2 -c prod --yes --no-wait
```

### Options

```
      --all[=true|false]                 Update every installed add-on, in dependency order
  -c, --cluster string                   EKS cluster name (env: REFRESH_CLUSTER; default: the active context; never the kubeconfig)
  -d, --dry-run[=true|false]             Print the plan and the verdict of the health gate, and change nothing
  -h, --help[=true|false]                help for update
      --no-wait[=true|false]             Return once AWS accepted the change
  -o, --output format                    Output format: table, json, yaml, plain (default table)
      --poll-interval duration           Time between two status polls (default 15s)
  -q, --quiet[=true|false]               Print no progress; questions, warnings, and the result still show
      --require-healthy[=true|false]     Stop on any health warning, and do not ask
      --skip-addon strings               Leave these add-ons out of --all, by exact name (default [])
      --skip-health-check[=true|false]   Skip the health gate before the change
      --version string                   Add-on version to move to, with exactly one add-on (default: the latest that the cluster can run)
      --wait-timeout duration            How long to wait for each add-on; 0 means no limit (default 5m0s)
  -y, --yes[=true|false]                 Do not prompt; required with -o json|yaml and without a terminal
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

* [refresh addon](refresh_addon.md)	 - Work with EKS add-ons


<!-- refresh gen-docs -->
