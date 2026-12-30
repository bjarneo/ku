# Features

## Cockpit overview

ku opens on a cockpit: a single-screen overview of the cluster. It shows the
server version, node readiness and any node pressure (DiskPressure,
MemoryPressure, NotReady, ...), CPU and memory bars, pod counts by phase plus
how many are not-ready or crashlooping, deployment readiness, and recent
warning events (deduplicated, with a recurrence count). Each resource bar has
three segments: live usage (from the metrics API), requested by pods but idle,
and free to schedule. The legend below the bars gives the values. When pods
are waiting for a node, a pending line shows the CPU and memory they ask for,
so you can see demand the cluster cannot place. It refreshes every few seconds. Reach it any time from the Overview
entry at the top of the nav, and press Enter on a nav resource (or `:` /
`Ctrl+K`) to drill in.

## Any resource, real columns

ku lists resources by asking the API server for the `Table` representation, the
same one `kubectl get` uses. Columns match what you expect for every kind,
including custom resources. Discovery builds the catalog and alias map (short
names like `po`, `deploy`, `svc`) at startup. If discovery is partial (an
aggregated API is down), ku warns instead of silently hiding kinds.

Jump anywhere with `:` (type a name or alias) or the `Ctrl+K` palette. The left
nav lists common kinds for quick access, and `O` opens upstream Kubernetes docs
for known built-in resources.

## Live tables

The table streams Kubernetes watch events for immediate updates and falls back to
polling when watch is unavailable. `/` filters rows client-side, and `F` applies
a server-side `-l` label selector to any resource. `Space` marks multiple rows
so `x` deletes only the chosen subset. `Backspace` returns to the previous view
in navigation history, and `u` jumps up to an object's controlling owner. `w`
toggles wide columns and `a` toggles all namespaces.

Cells are colored by meaning so lists are not flat: status/phase is green when
healthy, yellow when transient (Pending, ContainerCreating), and red when broken
(CrashLoopBackOff, Error, OOMKilled); the READY ratio and restart counts are
colored the same way; CPU%/MEM% turn yellow then red as they climb; and metadata
like age and IP is dimmed so names and problems stand out. The selected row is a
single highlight bar.

`S` sorts by a column: it opens a picker of the current columns, and re-picking
the active column flips direction (the sorted column header shows the direction).
Sorting is type-aware, so AGE sorts by duration, CPU/MEM and percentages sort
numerically, and names sort case-insensitively. Numeric columns default to
descending (largest/oldest first). Sorting composes with the `/` filter and
resets when you switch resources.

`C` shows the closest equivalent `kubectl` command for the current view: table,
cockpit, YAML detail, config summary, or logs. Press `y`, `c`, or `Enter` in
the overlay to copy it directly to the clipboard.

## Config summary and YAML

`Enter` opens a curated config summary for the selected object. Pods show live
usage when metrics are available, health, requests and limits, and pod spec
details. Workloads, Jobs, and CronJobs show status before overview fields.
Services, Ingresses, ConfigMaps, and Secrets get purpose-built summaries;
unknown kinds fall back to an overview plus spec summary. Recent Kubernetes
events targeting the object appear in an Events section (newest first, with
recurrence counts) so failures like scheduling or image pull errors are visible
without switching to the events list.

`d` opens a structured describe view with metadata, containers, volumes,
tolerations, conditions, live pod usage, and recent events. `y` opens the
object's YAML in a scrollable view (managed fields stripped), with theme-aware
syntax highlighting. Press `d` or `y` inside the detail view to switch between
describe and YAML, and press `S` to save the current view to a local file. `g` /
`G` jump to top and bottom. Secret `data` is base64-decoded in read-only views
for readability; editing a Secret still fetches raw base64 so saves stay valid.

The config summary, describe view, and YAML view share the same keyboard-driven
viewer as logs, so all four support copy, selection, wrap toggle (`w`), regex
filter (`/`), in-context search (`Ctrl+f` with `n` / `N`), and file export (`S`).
Press `v` to select lines and copy them clean (no styling), and `c` copies
everything.

## Live resource usage

On the nodes view, ku appends live CPU and memory usage with percentages from
the metrics API, the same numbers as `kubectl top nodes`. On the pods view it
appends per-pod CPU and memory (summed across containers), like `kubectl top
pods`. Both are best-effort: if metrics-server is not installed, the columns are
simply omitted.

## Edit, apply after confirm

`e` opens the object in your editor (`$EDITOR`, then `$VISUAL`, then whatever is
installed: nvim, vim, nano, or vi) in an overlay inside the TUI. Save and quit,
then confirm the apply. If you make no changes, nothing is sent. `Ctrl+\`
cancels without applying. ku rejects edits that change the object's kind or
name.

## Logs

`l` on a pod streams logs live in an overlay, starting with the last 1000 lines
(it prompts for the container when there are several). `L` on a Deployment,
StatefulSet, DaemonSet, or Job aggregates live logs across all matching pods and
containers, prefixed by `pod/container |`. Containers with a previous
terminated instance are marked in the picker. Press `p` in the log view to switch
between the current and previous instance. Previous logs are a finite 1000-line
snapshot and do not follow.

`f` toggles auto-scroll for current logs so you can read back through history;
`T` toggles kubelet RFC3339 timestamps (`--timestamps`); `g` / `G` jump to top
and bottom. Copy with the keyboard via `v` (see keybindings). The full line is
copied even when truncated on screen, with styling stripped. `/` filters by
regex and `w` toggles wrap.

## Jump to a pod's node

`N` on a pod switches to the nodes view with the pod's node already selected,
so you can check its capacity, pressure, and the rest of its pods without
hunting for it. Navigation only, so it works in read-only mode.

## List the pods for a node, workload, or Service

`P` on a node switches to the pods view showing only that node's pods across
all namespaces (a server-side `spec.nodeName=<node>` field selector). `P` on a
Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, or Service resolves its
label selector and switches to the pods view narrowed server-side with
`-l <selector>` in that object's namespace. The header shows a `node` or `pods`
chip while the scope is active, and `C` includes the matching selector flag.
Press `esc` to drop the scope and see all pods again; switching resource or
context also clears it. Navigation only, so it works in read-only mode.

## Port-forward a Pod or Service

`p` on a Pod or Service opens a port picker in edit mode. Choose a listed port,
or type `local:port` (or any TCP port number on a Pod, even if undeclared in
`containerPorts`) to set the local machine port yourself:

- `8080:http` forwards local port `8080` to port `http`.
- `18080:80` forwards local port `18080` to port `80`.

Pods forward directly to the selected pod. ClusterIP and NodePort Services
resolve their selector to a running backing pod and resolve named targetPorts
when needed. Both start a local TCP forward in the background. If you pick a
port without typing a local port, the local port defaults to the target port.
For low ports like `80`, type `8080:80` so the local bind uses `8080` instead.

Active forwards show as a `pf` count in the header. To view or stop them, open
the command palette with `Ctrl+K`, pick `Port-forwards`, then select a forward.
Selecting a forward stops it. Forwards are also stopped when you quit ku or
switch Kubernetes context.

## Shell into a pod or node

`s` on a pod opens an interactive shell in an overlay, run inside the TUI using
a virtual terminal. It runs `bash` if present, otherwise `sh`, over the cluster's
exec stream (WebSocket with SPDY fallback, like kubectl). `Ctrl+\` detaches; the
overlay also closes when you `exit`. Paste with `Ctrl+Shift+V`; `Ctrl+V` is sent
to the running shell/program. Mouse input is only captured here, for terminal
programs that enable mouse tracking. The panel keeps the standard TUI border.

`s` on a node opens a node shell the way `kubectl debug node` does: it spawns a
short-lived privileged debug pod pinned to the node, with the host filesystem
mounted at `/host`, and drops you into a `chroot /host` shell. The debug pod is
deleted when you exit or detach. Override the image with `$KU_DEBUG_IMAGE`
(default `busybox`). This needs permission to create privileged pods, so it may
be blocked on clusters with restrictive Pod Security settings.

## Plugins

Bind your own keys to external commands in `~/.config/ku/config.yaml`. A plugin
is scoped to resources, receives the selected row as `$NAMESPACE`, `$NAME`,
`$RESOURCE`, `$CONTEXT` and `$CLUSTER`, and runs either detached with a result
notice or inside the embedded terminal. Typical uses: open the row in a web
dashboard, jump to the CI job behind a runner pod, or run a describe pipeline.
See [Configuration](configuration.md#plugins) for the fields and examples.

## Scale, restart, trigger, delete, and lifecycle ops

`s` on a workload (deployment, statefulset, replicaset) prompts for a replica
count. `R` triggers a rolling restart of a deployment, statefulset, or daemonset
(the same restartedAt-annotation mechanism kubectl uses), after a confirm. `t`
on a CronJob creates a one-off Job from its job template, after a confirm. `x`
deletes the selected object (or all rows marked with `Space`) after a confirm.
`X` deletes every row currently displayed in the table, respecting any active
filter or scope, after a confirm.

The command palette (`Ctrl+K`) also exposes edit-mode lifecycle actions: force
delete (`grace=0`), pod eviction (honoring PodDisruptionBudgets), CronJob
suspend/resume, Deployment rollout pause/resume, Deployment revision history and
rollback, ephemeral debug containers for distroless pods, tar-based file copy
to/from pods, and applying local YAML manifests. In read-only and edit modes,
the palette also offers Helm v3 release inspection and RBAC permission checks
(`SelfSubjectAccessReview`).

The bottom bar is context-aware: it shows logs and shell for pods, port-forward
for Services, scale and restart for workloads, and trigger for CronJobs, so the
relevant actions are always in view.

## Namespaces and contexts

`n` picks a namespace, `a` toggles all-namespaces, and `c` switches context.
Switching context rebuilds the client, the resource catalog, and the left nav.
Your last context and namespace are remembered in `~/.config/ku/state.json` for
next launch.

## Impersonation

`--as`, `--as-group` and `--as-uid` make every call in the session act as
another identity, the same as the kubectl flags of those names. Use it to reach
objects your own kubeconfig user may not touch, for example deleting something
only a cluster admin may delete.

```
ku --edit --as system:admin --as-group system:masters
```

`--as-group` is repeatable. A group or a uid without a user is rejected before
the session starts, with a message naming the flag, rather than surfacing later
as a kubeconfig load error.

While impersonation is active the header carries an `as` chip, showing the user
name and a group count. The `C` command preview includes the flags, so the
printed `kubectl` line reproduces what the session is doing.

The identity survives a context switch with `c`, since the rebuilt client keeps
it. It is never persisted: `state.json` holds only context, namespace and theme,
so the next launch runs as you again.

Impersonation changes who you are, not what edit mode allows. The session is
still read-only unless you pass `--edit` or press `Shift+E`.
