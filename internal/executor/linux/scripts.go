package linux

import "strings"

// jobRunnerScript is the ExecStart of a runner job, installed root-owned
// 0755. systemd starts it as tentmaker-runner with the JIT config on stdin.
// It writes the config to a 0600 file in the job's own directory, reads it
// back and deletes it, and hands it to actions/runner through
// ACTIONS_RUNNER_INPUT_JITCONFIG, which the runner reads and then clears.
const jobRunnerScript = `#!/bin/bash
# Tentmaker job runner. Installed by tentmaker setup; root-owned, do not edit.
#   job-runner <jobs dir> <name>     stdin: the job's single-use JIT config
set -euo pipefail
umask 077
jobs=${1:-}
name=${2:-}
[[ $name =~ ^[a-z0-9][a-z0-9-]{2,62}$ ]] || { echo "tentmaker job-runner: bad name" >&2; exit 2; }
dir=$jobs/$name
[[ -d $dir && ! -L $dir && -O $dir ]] || { echo "tentmaker job-runner: no job dir" >&2; exit 2; }
rm -f -- "$dir/jit"
cat > "$dir/jit"
if [[ ! -s $dir/jit ]]; then rm -f -- "$dir/jit"; echo "tentmaker job-runner: empty JIT config" >&2; exit 2; fi
cfg=$(<"$dir/jit")
rm -f -- "$dir/jit"
exec </dev/null
export ACTIONS_RUNNER_INPUT_JITCONFIG=$cfg
unset cfg
cd "$dir/runner"
exec ./run.sh
`

// dockerShim is first on every job's PATH as docker. Podman's Docker API
// takes the PidsLimit 0 the Docker CLI sends on every create as a limit of
// one process, so a job container couldn't fork. Give create and run a real
// limit unless the caller set one.
//
// It also handles the Actions cache rename for containers (patch.go): the
// runner passes -e ACTIONS_RESULTS_ORL and -e ACTIONS_CACHE_ORL, holding
// GitHub's service, to container steps and job containers. When
// TENTMAKER_CONTAINER_CACHE_URL is set (podnet's cache bridge is active for
// this job), the shim points containers at Tentmaker's local cache via
// host.containers.internal; otherwise it gives containers GitHub's values
// back. Everything else goes through unchanged and no value lands in argv.
const dockerShimTemplate = `#!/bin/bash
# Tentmaker docker shim. Installed by tentmaker setup; root-owned, do not edit.
real=@DOCKER@
args=("$@")
i=0
[[ ${args[0]:-} == container ]] && i=1
case ${args[i]:-} in
  create|run|exec)
    extra=()
    added_v2=0
    for v in ACTIONS_RESULTS ACTIONS_CACHE; do
      orl=${v}_ORL
      [[ -n ${!orl+set} ]] || continue
      for a in "${args[@]:i+1}"; do
        if [[ $a == "$orl" || $a == "--env=$orl" ]]; then
          if [[ -n ${TENTMAKER_CONTAINER_CACHE_URL:-} ]]; then
            export "${v}_URL=${TENTMAKER_CONTAINER_CACHE_URL}"
            extra+=(-e "${v}_URL")
            if [[ $added_v2 -eq 0 ]]; then
              export ACTIONS_CACHE_SERVICE_V2=True
              extra+=(-e ACTIONS_CACHE_SERVICE_V2)
              added_v2=1
            fi
          else
            export "${v}_URL=${!orl}"
            extra+=(-e "${v}_URL")
          fi
          break
        fi
      done
    done
    if [[ -n ${TENTMAKER_CONTAINER_CACHE_URL:-} ]]; then
      base=${TENTMAKER_CONTAINER_CACHE_URL%/}
      for bv in TURBO_API TENTMAKER_BAZEL_CACHE TENTMAKER_GRADLE_CACHE; do
        [[ ${!bv:-} == http://127.0.0.1:* ]] || continue
        has=0
        for a in "${args[@]:i+1}"; do
          if [[ $a == "$bv" || $a == "$bv="* || $a == "--env=$bv" || $a == "--env=$bv="* ]]; then
            has=1
            break
          fi
        done
        if [[ $has -eq 0 ]]; then
          if [[ $bv == TENTMAKER_GRADLE_CACHE ]]; then
            export "${bv}=${base}/cache/"
          else
            export "${bv}=${base}"
          fi
          extra+=(-e "$bv")
        fi
      done
      if [[ ${args[i]} != exec && -n ${TENTMAKER_CONTAINER_GRADLE_INIT:-} && -r ${TENTMAKER_CONTAINER_GRADLE_INIT} ]]; then
        has_g=0
        for a in "${args[@]:i+1}"; do
          if [[ $a == *"/root/.gradle/init.d/tentmaker-build-cache.gradle"* ]]; then
            has_g=1
            break
          fi
        done
        if [[ $has_g -eq 0 ]]; then
          extra+=(-v "${TENTMAKER_CONTAINER_GRADLE_INIT}:/root/.gradle/init.d/tentmaker-build-cache.gradle:ro")
        fi
      fi
    fi
    pids=(--pids-limit 4096)
    [[ ${args[i]} == exec ]] && pids=()
    for a in "${args[@]:i+1}"; do
      [[ $a == --pids-limit || $a == --pids-limit=* ]] && pids=()
    done
    exec "$real" "${args[@]:0:i+1}" "${pids[@]}" "${extra[@]}" "${args[@]:i+1}"
    ;;
esac
exec "$real" "$@"
`

func dockerShim(realDocker string) string {
	return strings.ReplaceAll(dockerShimTemplate, "@DOCKER@", shellQuote(realDocker))
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

const sliceUnit = `# Written by tentmaker setup. Every CI job, and the CI user's own manager with
# its rootless containers, runs here; the daemon sets MemoryMax and CPUQuota at
# runtime to the pool budget.
[Unit]
Description=Tentmaker CI jobs
Before=slices.target

[Slice]
MemoryAccounting=yes
CPUAccounting=yes
TasksAccounting=yes
`

// userManagerDropIn puts the CI user's manager (podman.service and every
// rootless container) in the pool's slice, and hides tailscaled's socket
// from it as the job units do. It starts after tailscaled so the socket
// directory exists when its mount namespace is built.
var userManagerDropIn = `# Written by tentmaker setup. The CI user's manager (podman.service and every
# rootless container) counts against the Tentmaker pool limit and can't reach
# tailscaled's local API.
[Unit]
After=tailscaled.service

[Service]
Slice=tentmaker.slice
` + inaccessible(TailscalePaths)

func inaccessible(paths []string) string {
	var b strings.Builder
	for _, p := range paths {
		b.WriteString("InaccessiblePaths=-" + p + "\n")
	}
	return b.String()
}

const rsharedUnit = `# Written by tentmaker setup. WSL mounts / private; rootless podman needs it shared.
[Unit]
Description=Tentmaker: make / a shared mount for rootless podman (WSL)
DefaultDependencies=no
After=local-fs.target
Before=user@@UID@.service

[Service]
Type=oneshot
ExecStart=/usr/bin/mount --make-rshared /
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
`
