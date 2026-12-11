#!/usr/bin/env bash
# Absence must be proven, including stopped workloads. A Docker lookup failure
# is not evidence that a fresh project or its persistent volumes are unused.
owned_compose_project_absent() {
  local project="$1"
  [[ -n "$project" && "$project" == "${COMPOSE_PROJECT_NAME:-}" ]] || return 1
  local resources
  resources="$(docker ps -aq --filter "label=com.docker.compose.project=$project")" || return 1
  [[ -z "$resources" ]] || return 1
  resources="$(docker volume ls -q --filter "label=com.docker.compose.project=$project")" || return 1
  [[ -z "$resources" ]] || return 1
  resources="$(docker network ls -q --filter "label=com.docker.compose.project=$project")" || return 1
  [[ -z "$resources" ]]
}

# Remove only the explicitly named benchmark project, including optional
# diagnostic services. This is teardown for an owned run, never fresh startup.
down_owned_compose() {
  local project="$1"
  shift
  [[ -n "$project" && "$project" == "${COMPOSE_PROJECT_NAME:-}" ]] || return 1
  docker compose "$@" --profile off-diagnostics down -v --remove-orphans >/dev/null || return 1
  owned_compose_project_absent "$project"
}

# Normalize the complete owned directory set. Each member has independent
# Author custody. The OFF GraphOnly profile additionally has a Snapshot spool.
owned_compose_volume_layout() {
  local project="$1" owner="$2"
  jq -ec --arg project "$project" --arg owner "$owner" '
    select(.name==$project) | . as $configuration |
    [range(0;3) | "lantern-\(.)" as $service |
      $configuration.services[$service] | select(.user==$owner) |
      [.volumes[] | select(.type=="volume" or .target=="/state" or .target=="/data" or
        .target=="/var/lib/lantern-author" or .target=="/var/lib/lantern-snapshot-spool")] as $mounts |
      select(($mounts | map(.target) | sort)==["/data","/state","/var/lib/lantern-author"] or
        ($mounts | map(.target) | sort)==["/data","/state","/var/lib/lantern-author","/var/lib/lantern-snapshot-spool"]) |
      select(all($mounts[]; .type=="volume" and .read_only!=true and
        ((.target=="/data" or .target=="/state") or .volume.nocopy==true))) |
      {service:$service, mounts:[$mounts[] | . as $mount |
        $configuration.volumes[$mount.source] |
        select(.external!=true and (.name|type)=="string" and
          (.driver==null or .driver=="local") and (.driver_opts==null or .driver_opts=={})) |
        {source:$mount.source,target:$mount.target,volume:.name}]} |
      select((.mounts | map(.target) | sort)==($mounts | map(.target) | sort))] as $services |
    select(($services|length)==3 and
      ([$services[].mounts|length] | unique | length)==1) |
    [$services[].mounts[]] as $mounts |
    select(($mounts|length)==9 or ($mounts|length)==12) |
    select(($mounts|map(.volume)|unique|length)==($mounts|length) and
      ($configuration.volumes|keys|sort)==($mounts|map(.source)|sort)) |
    {count:($mounts|length),services:$services}
  '
}

# Called only after the named project was proven absent. Refuse an existing
# workload, foreign/shared volume or any contents before changing ownership.
# Only the exact nine or twelve newly-created directories enter the initializer.
initialize_owned_compose_volumes() {
  local project="$1" image="$2" owner="$3"
  shift 3
  [[ -n "$project" && "$project" == "${COMPOSE_PROJECT_NAME:-}" && "$image" =~ ^sha256:[0-9a-f]{64}$ && "$owner" =~ ^[1-9][0-9]*:[0-9]+$ ]] || return 1
  if [[ "${LOCAL_TIME_ACTIVE:-0}" == 1 ]]; then
    local_time_assert_fixture_only || return 1
  else
    owned_compose_project_absent "$project" || return 1
  fi
  local configuration layout expected expected_count existing name
  configuration="$(docker compose "$@" config --format json)" || return 1
  layout="$(owned_compose_volume_layout "$project" "$owner" <<<"$configuration")" || return 1
  expected="$(jq -er '.services[].mounts[].volume' <<<"$layout")" || return 1
  expected_count="$(jq -er '.count' <<<"$layout")" || return 1
  existing="$(docker volume ls --format '{{.Name}}')" || return 1
  for name in $expected; do
    [[ "$name" =~ ^[A-Za-z0-9][A-Za-z0-9_.-]+$ && $'\n'"$existing"$'\n' != *$'\n'"$name"$'\n'* ]] || return 1
  done
  docker compose "$@" create lantern-0 lantern-1 lantern-2 >/dev/null || return 1
  local service container identity volumes volume label wanted seen="|" index=0 expected_mounts='[]' volume_runtime_owner="$owner"
  local -a mounts=()
  for service in lantern-0 lantern-1 lantern-2; do
    container="$(docker compose "$@" ps -aq "$service")" || return 1
    [[ "$container" =~ ^[0-9a-f]{12,64}$ ]] || return 1
    identity="$(docker inspect --format '{{json .}}' "$container")" || return 1
    if [[ "${LOCAL_TIME_ACTIVE:-0}" == 1 ]]; then local_time_assert_route <<<"$identity" || return 1; fi
    if [[ "${LOCAL_TIME_ACTIVE:-0}" == 1 ]]; then local_time_ntp_original "$service" <<<"$identity" || return 1; fi
    wanted="$(jq -ec --arg service "$service" '.services[] | select(.service==$service) | .mounts | map({target,volume}) | sort_by(.target)' <<<"$layout")" || return 1
    volumes="$(jq -er --arg project "$project" --arg image "$image" --arg owner "$owner" --arg service "$service" --argjson wanted "$wanted" '
      select(.Config.Labels["com.docker.compose.project"]==$project and
        .Config.Labels["com.docker.compose.service"]==$service and
        .Config.User==$owner and .Image==$image and .State.Status=="created") |
      [.Mounts[] | select(.Type=="volume" or .Destination=="/state" or .Destination=="/data" or
        .Destination=="/var/lib/lantern-author" or .Destination=="/var/lib/lantern-snapshot-spool")] |
      select(all(.[]; .Type=="volume" and .RW==true)) |
      select((map({target:.Destination,volume:.Name}) | sort_by(.target))==$wanted) |
      sort_by(.Destination)[] | .Name
    ' <<<"$identity")" || return 1
    for volume in $volumes; do
      [[ "$volume" =~ ^[A-Za-z0-9][A-Za-z0-9_.-]+$ && "$seen" != *"|$volume|"* ]] || return 1
      [[ $'\n'"$expected"$'\n' == *$'\n'"$volume"$'\n'* ]] || return 1
      label="$(docker volume inspect --format '{{index .Labels "com.docker.compose.project"}}' "$volume")" || return 1
      [[ "$label" == "$project" ]] || return 1
      seen+="$volume|"
      mounts+=(--mount "type=volume,source=$volume,target=/owned/$index,volume-nocopy")
      expected_mounts="$(jq -c --arg volume "$volume" --arg target "/owned/$index" '.+[{Name:$volume,Destination:$target,RW:true,Type:"volume"}]' <<<"$expected_mounts")" || return 1
      index=$((index + 1))
    done
  done
  [[ "$index" == "$expected_count" ]] || return 1
  # Image copy-up preserves private /state ownership and mode 0700. Permit
  # read/search for the complete emptiness check before any ownership change;
  # DAC_READ_SEARCH does not bypass write permissions like DAC_OVERRIDE.
  run_owned_compose_initializer "$project" "$image" 0:0 compose-volume-initializer volume-init 300 validate_owned_compose_volume_initializer \
    --network=none --read-only \
    --cap-drop=ALL --cap-add=CHOWN --cap-add=DAC_READ_SEARCH --pids-limit=64 --memory=64m \
    --entrypoint /bin/sh \
    "${mounts[@]}" "$image" -c '
      set -eu
      case "$2" in 9|12) ;; *) exit 2 ;; esac
      index=0
      while test "$index" -lt "$2"; do
        directory="/owned/$index"
        test ! -L "$directory" && test -d "$directory" || exit 2
        # The marker preserves trailing newlines, including a newline-only
        # filename. An unsuccessful listing must never prove emptiness.
        contents="$(ls -A "$directory" && printf x)" || exit 2
        test "$contents" = x || exit 2
        index=$((index + 1))
      done
      index=0
      while test "$index" -lt "$2"; do
        directory="/owned/$index"
        chown 0:0 "$directory"
        chmod 700 "$directory"
        chown "$1" "$directory"
        index=$((index + 1))
      done
    ' fixture "$owner" "$expected_count" || return "$?"
}

# Preparers create a stopped, identity-checked daemon object before
# any write starts. The same bounded supervisor owns normal exit and failure.
run_owned_compose_initializer() {
  local project="$1" image="$2" owner="$3" kind="$4" service="$5" start_rounds="$6" validator="$7"
  shift 7
  local compose_service="${service%-security-init}"
  if [[ "$kind" == compose-author-preparer ]]; then compose_service="${service%-author-*}"; fi
  local supervisor="" interrupted=0 status previous_int previous_term
  previous_int="$(trap -p INT)"; previous_term="$(trap -p TERM)"
  trap 'interrupted=130; [[ -z "$supervisor" ]] || kill -TERM "$supervisor" 2>/dev/null || true' INT
  trap 'interrupted=143; [[ -z "$supervisor" ]] || kill -TERM "$supervisor" 2>/dev/null || true' TERM
  (
    local private="" nonce="" initializer="${project}-${service}" initializer_id="" command_pid="" initialized="" baseline="" initializer_message_fd
    local initializer_launching=0 initializer_pending_signal=0
    local -a environment_args=()
    umask 077
    exec {initializer_message_fd}>&2
    initializer_interrupted() {
      # Publish custody before EXIT can inspect command_pid. A signal arriving
      # in this small launch window is honored immediately after registration.
      if (( initializer_launching != 0 )); then
        if (( initializer_pending_signal == 0 )); then initializer_pending_signal="$1"; fi
      else exit "$1"; fi
    }
    initializer_command() {
      local round result=0 limit="${initializer_command_rounds:-300}"
      initializer_launching=1
      # Close only the extra diagnostic descriptor in the asynchronous child;
      # preserve the same command/PID and its existing private stdout/stderr.
      "$@" {initializer_message_fd}>&- &
      command_pid=$!
      initializer_launching=0
      if (( initializer_pending_signal != 0 )); then
        local pending_status="$initializer_pending_signal"
        initializer_pending_signal=0
        exit "$pending_status"
      fi
      for ((round=0; round<limit; round++)); do
        kill -0 "$command_pid" 2>/dev/null || break
        sleep 0.1
      done
      if kill -0 "$command_pid" 2>/dev/null; then
        kill -TERM "$command_pid" 2>/dev/null || true
        for round in {1..20}; do
          kill -0 "$command_pid" 2>/dev/null || break
          sleep 0.1
        done
        kill -KILL "$command_pid" 2>/dev/null || true
        result=124
      fi
      wait "$command_pid" || result=$?
      command_pid=""
      return "$result"
    }
    initializer_identity() {
      jq -e --arg project "$project" --arg service "$compose_service" --arg image "$image" --arg owner "$owner" --arg name "$initializer" --arg kind "$kind" --arg nonce "$nonce" '
        (.Id|test("^[0-9a-f]{64}$")) and .Name==("/"+$name) and
        .Config.Labels["com.docker.compose.project"]==$project and
        .Config.Labels["com.docker.compose.service"]==$service and
        .Config.Labels["com.docker.compose.oneoff"]=="True" and
        .Config.Labels["lantern.owner"]==$kind and .Config.Labels["lantern.initializer"]==$nonce and
        .Config.User==$owner and .Image==$image
      ' <<<"$initialized" >/dev/null
    }
    initializer_fingerprint() {
      # Docker may represent the default-enabled OOM killer as false or null.
      # Keep true distinct and retain every other fingerprint field unchanged.
      jq -Sc '
        .HostConfig.OomKillDisable as $oom |
        if $oom==null or ($oom|type)=="boolean" then
          .HostConfig.OomKillDisable=($oom // false)
        else error("invalid initializer OomKillDisable") end |
        {Id,Name,Image,Config,HostConfig,Mounts:(.Mounts|sort_by(.Destination))}
      ' <<<"$initialized"
    }
    initializer_matches() {
      initializer_identity && [[ -n "$baseline" && "$(initializer_fingerprint)" == "$baseline" ]]
    }
    finish_initializer() {
      local exit_status=$? target
      trap - EXIT; trap '' INT TERM
      if [[ -n "$command_pid" ]]; then
        kill -TERM "$command_pid" 2>/dev/null || true
        kill -KILL "$command_pid" 2>/dev/null || true
        wait "$command_pid" 2>/dev/null || true
        command_pid=""
      fi
      if [[ -n "$private" && -n "$initializer" ]]; then
        target="${initializer_id:-$initializer}"
        if initializer_command docker inspect --format '{{json .}}' "$target" > "$private/terminal-inspect.json"; then
          initialized="$(cat "$private/terminal-inspect.json")"
          if initializer_matches; then
            if jq -e '.State.Running==true' <<<"$initialized" >/dev/null; then
              initializer_command docker stop --time 10 "$initializer_id" > "$private/stop.log" 2>&1 || exit_status=1
            fi
            if ! initializer_command docker inspect --format '{{json .}}' "$initializer_id" > "$private/terminal-inspect.json"; then
              exit_status=1
            else
              initialized="$(cat "$private/terminal-inspect.json")"
              if initializer_matches && jq -e '.State.Running==true' <<<"$initialized" >/dev/null; then
                initializer_command docker kill --signal KILL "$initializer_id" > "$private/kill.log" 2>&1 || exit_status=1
                if initializer_command docker inspect --format '{{json .}}' "$initializer_id" > "$private/terminal-inspect.json"; then
                  initialized="$(cat "$private/terminal-inspect.json")"
                else
                  exit_status=1
                fi
              fi
              if ! initializer_matches || ! jq -e '.State.Running==false and (.State.Status=="exited" or .State.Status=="created")' <<<"$initialized" >/dev/null; then
                echo 'initializer terminal inactivity could not be verified' >&"$initializer_message_fd"
                exit_status=1
              elif jq -e '.State.Status=="exited"' <<<"$initialized" >/dev/null; then
                initializer_command docker wait "$initializer_id" > "$private/wait.log" 2>&1 || exit_status=1
              fi
            fi
            initializer_command docker logs "$initializer_id" > "$private/initializer.log" 2>&1 || exit_status=1
          else
            # An unsuccessful create cannot run native code. An identity or
            # fingerprint mismatch never authorizes stopping a foreign object.
            echo 'initializer identity unverified; container retained without signaling' >&"$initializer_message_fd"
            exit_status=1
          fi
        elif [[ -n "$initializer_id" ]]; then
          echo 'initializer terminal state could not be verified' >&"$initializer_message_fd"
          exit_status=1
        fi
      fi
      if [[ -n "$private" ]]; then
        if (( exit_status == 0 )); then rm -r -- "$private" || exit_status=1
        else echo "initializer private evidence retained at $private" >&"$initializer_message_fd"; fi
      fi
      exit "$exit_status"
    }
    trap finish_initializer EXIT
    trap 'initializer_interrupted 130' INT; trap 'initializer_interrupted 143' TERM
    [[ "$project" == "${COMPOSE_PROJECT_NAME:-}" && "$image" =~ ^sha256:[0-9a-f]{64}$ ]] || exit 1
    private="$(mktemp -d "${TMPDIR:-/tmp}/lantern-owned-init.XXXXXXXX")" || exit 1
    nonce="${private##*/}"
    if [[ "$kind" == compose-security-initializer || "$kind" == compose-author-preparer ]]; then
      jq -er --arg kind "$kind" '
        .Config.Env |
        if length>0 and all(.[]; type=="string" and ((contains("\r") or contains("\n") or contains("\u0000"))|not)) then
          .[] | select($kind!="compose-security-initializer" or
            (startswith("LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE=") or startswith("LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE=")|not))
        else error("invalid initializer environment") end
      ' <<<"$original" > "$private/environment" || exit 1
      environment_args=(--env-file "$private/environment")
    fi
    initializer_command docker create --pull never --name "$initializer" --user "$owner" \
      --label "com.docker.compose.project=$project" --label "com.docker.compose.service=$compose_service" \
      --label com.docker.compose.oneoff=True --label "lantern.owner=$kind" --label "lantern.initializer=$nonce" \
      "${environment_args[@]}" "$@" > "$private/created-id" || exit 1
    initializer_id="$(cat "$private/created-id")"
    [[ "$initializer_id" =~ ^[0-9a-f]{64}$ ]] || exit 1
    initializer_command docker inspect --format '{{json .}}' "$initializer_id" > "$private/created.json" || exit 1
    initialized="$(cat "$private/created.json")"
    initializer_identity && "$validator" && jq -e '.State.Status=="created" and .State.Running==false' <<<"$initialized" >/dev/null || exit 1
    if [[ "$kind" == compose-security-initializer && "${LOCAL_TIME_ACTIVE:-0}" == 1 ]]; then
      local_time_assert_route <<<"$initialized" || exit 1
    fi
    baseline="$(initializer_fingerprint)" || exit 1
    initializer_command_rounds="$start_rounds" initializer_command docker start --attach "$initializer_id" > "$private/start.log" 2>&1 || exit 1
    initializer_command docker inspect --format '{{json .}}' "$initializer_id" > "$private/completed.json" || exit 1
    initialized="$(cat "$private/completed.json")"
    initializer_matches && jq -e '.State.Status=="exited" and .State.Running==false and .State.ExitCode==0' <<<"$initialized" >/dev/null || exit 1
    if [[ "$kind" == compose-security-initializer && -n "${heap_source:-}" ]]; then
      printf '%s\n' "$initialized" | owned_compose_heap_controller bind-clone-after \
        --directory "$heap_root" --service "${service%-security-init}" || exit 1
    fi
    initializer_command docker wait "$initializer_id" > "$private/wait.log" 2>&1 || exit 1
    if [[ "$kind" == compose-security-initializer && "${LOCAL_TIME_ACTIVE:-0}" == 1 ]]; then
      local_time_record_initializer "${service%-security-init}" <<<"$initialized" || exit 1
    fi
    if [[ "$kind" == compose-bind-identity-probe ]]; then
      retain_owned_compose_bind_probe "$private" || exit 1
    fi
    if [[ "$kind" == compose-author-preparer ]]; then
      initializer_command docker logs "$initializer_id" > "$private/author.stdout" 2> "$private/author.stderr" || exit 1
      [[ "$(wc -c < "$private/author.stdout")" -le 262144 ]] || exit 1
    fi
    initializer_command docker rm "$initializer_id" > "$private/remove.log" 2>&1 || exit 1
    if [[ "$kind" == compose-bind-identity-probe ]]; then
      cp "$private/remove.log" "$bind_proof_directory/probe-remove.log" || exit 1
    fi
    initializer=""
    if [[ "$kind" == compose-author-preparer ]]; then
      cat "$private/author.stdout" || exit 1
    fi
  ) &
  supervisor=$!
  if (( interrupted != 0 )); then kill -TERM "$supervisor" 2>/dev/null || true; fi
  while :; do
    if wait "$supervisor"; then status=0; else status=$?; fi
    kill -0 "$supervisor" 2>/dev/null || break
  done
  trap - INT TERM
  [[ -z "$previous_int" ]] || eval "$previous_int"
  [[ -z "$previous_term" ]] || eval "$previous_term"
  if (( interrupted != 0 )); then return "$interrupted"; fi
  return "$status"
}

# The host fixture passes only the stopped command. Pin its execution to the
# same Compose inputs and immutable image used to create the three workloads.
write_owned_compose_author_launcher() {
  local workspace="$1" directory="$2" project="$3" image="$4" owner="$5" helper="$6"
  shift 6
  local executable="$workspace/compose-author-runner"
  [[ "$workspace" == /* && -d "$workspace" && ! -L "$workspace" &&
     "$directory" == "$workspace/trust" && -d "$directory" && ! -L "$directory" &&
     "$helper" == /* && -f "$helper" && "$#" -gt 0 ]] || return 1
  (
    umask 077
    set -o noclobber
    {
      printf '#!/usr/bin/env bash\nset -euo pipefail\n'
      printf 'source %q\n' "$helper"
      printf 'author_compose_files=('
      printf '%q ' "$@"
      printf ')\n'
      printf 'run_owned_compose_author_request %q %q %q %q "$@"\n' "$directory" "$project" "$image" "$owner"
    } > "$executable" || exit 1
    chmod 700 "$executable"
  ) || return 1
  printf '%s\n' "$executable"
}

run_owned_compose_author_request() {
  local directory="$1" project="$2" image="$3" owner="$4" member="$5"
  shift 5
  [[ "$#" -ge 2 && "$project" == "${COMPOSE_PROJECT_NAME:-}" && -n "$project" && "$image" =~ ^sha256:[0-9a-f]{64}$ &&
     "$owner" =~ ^[1-9][0-9]*:[0-9]+$ && "$member" =~ ^lantern-[012]$ && "$1" == data-author ]] || return 1
  local operation="$2"
  case "$operation" in
    enrollment) [[ "$#" == 2 ]] || return 1 ;;
    init)
      [[ "$#" == 11 && "$3" == --target && "$4" == /state/graph &&
         "$5" == --domain-sha256 && "$6" =~ ^[0-9a-f]{64}$ && "$7" == --member-id &&
         "$8" =~ ^[0-9a-f]{32}$ && "$9" == --public-key && "${10}" =~ ^[0-9a-f]{64}$ && "${11}" == --json ]] || return 1
      ;;
    status) [[ "$#" == 5 && "$3" == --target && "$4" == /state/graph && "$5" == --json ]] || return 1 ;;
    propose-genesis)
      [[ "$member" == lantern-0 && "$#" == 9 && "$3" == --target && "$4" == /state/graph &&
         "$5" == --plan && "$6" == /run/lantern-config/data-author-genesis-plan.json &&
         "$7" == --roster && "$8" == /run/lantern-config/data-author-genesis-roster.json && "$9" == --base64 ]] || return 1
      ;;
    *) return 1 ;;
  esac
  local material="$directory/$member" configuration layout container original state_volume author_volume spool_volume="" receipt author_mounts author_command effective_material
  [[ "$material" == /* && -d "$material" && ! -L "$material" && "$material" != *','* && "$material" != *'"'* &&
     ! "$material" =~ [[:cntrl:]] ]] || return 1
  configuration="$(docker compose "${author_compose_files[@]}" config --format json)" || return 1
  layout="$(owned_compose_volume_layout "$project" "$owner" <<<"$configuration")" || return 1
  case "$(jq -er '.count' <<<"$layout")" in
    9)
      receipt=true
      [[ "$operation" == status || "$operation" == propose-genesis ]] || return 1
      ;;
    12)
      receipt=false
      [[ "$operation" != status ]] || return 1
      spool_volume="$(jq -er --arg member "$member" '.services[] | select(.service==$member).mounts[] | select(.target=="/var/lib/lantern-snapshot-spool").volume' <<<"$layout")" || return 1
      [[ "$spool_volume" =~ ^[A-Za-z0-9][A-Za-z0-9_.-]+$ ]] || return 1
      ;;
    *) return 1 ;;
  esac
  jq -e --arg member "$member" --arg material "$material" '
    [.services[$member].volumes[] | select(.target=="/run/lantern-config")] ==
    [.services[$member].volumes[] | select(.target=="/run/lantern-config" and .type=="bind" and .source==$material and .read_only==true)] and
    ([.services[$member].volumes[] | select(.target=="/run/lantern-config")] | length==1)
  ' <<<"$configuration" >/dev/null || return 1
  state_volume="$(jq -er --arg member "$member" '.services[] | select(.service==$member).mounts[] | select(.target=="/state").volume' <<<"$layout")" || return 1
  author_volume="$(jq -er --arg member "$member" '.services[] | select(.service==$member).mounts[] | select(.target=="/var/lib/lantern-author").volume' <<<"$layout")" || return 1
  local volume
  local -a owned_volumes=("$state_volume" "$author_volume")
  if [[ "$receipt" == false ]]; then owned_volumes+=("$spool_volume"); fi
  for volume in "${owned_volumes[@]}"; do
    [[ "$volume" =~ ^[A-Za-z0-9][A-Za-z0-9_.-]+$ ]] || return 1
    [[ "$(docker volume inspect --format '{{index .Labels "com.docker.compose.project"}}' "$volume")" == "$project" ]] || return 1
  done
  container="$(docker compose "${author_compose_files[@]}" ps -aq "$member")" || return 1
  [[ "$container" =~ ^[0-9a-f]{12,64}$ ]] || return 1
  original="$(docker inspect --format '{{json .}}' "$container")" || return 1
  author_mounts="$(jq -ec --arg member "$member" --arg project "$project" --arg image "$image" --arg owner "$owner" \
    --arg material "$material" --arg state "$state_volume" --arg custody "$author_volume" --arg spool "$spool_volume" --arg operation "$operation" --argjson receipt "$receipt" '
    def env($key; $value): [.Config.Env[] | select(startswith($key+"="))]==[$key+"="+$value];
    def off($key; $value): [.Config.Env[] | select(startswith($key+"="))] | length==0 or .==[$key+"="+$value];
    select(.Config.Labels["com.docker.compose.project"]==$project and .Config.Labels["com.docker.compose.service"]==$member and
      .Image==$image and .Config.User==$owner and .State.Status=="created" and .State.Running==false and
      env("LANTERN_DATA_DIR"; "/state/graph") and env("LANTERN_DATA_AUTHOR_CUSTODY_FILE"; "/var/lib/lantern-author/custody.json") and
      env("LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE"; "/run/lantern-config/data-author-genesis-certificate.bin") and
      env("LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE"; "/run/lantern-config/data-author-genesis-roster.json") and
      (if $receipt then env("LANTERN_AUTH_MODE"; "oidc") and env("LANTERN_RECEIPT_MODE"; "restart") and
        ([.Config.Env[] | select(startswith("LANTERN_SECURITY_CONFIG_JSON="))] | length==1)
       else off("LANTERN_AUTH_MODE"; "off") and off("LANTERN_RECEIPT_MODE"; "graph-only") and
        all(.Config.Env[]; startswith("LANTERN_SECURITY_CONFIG_JSON=")|not) end) and
      ([.Config.Env[] | split("=")[0]] | length==(unique|length)) and
      all(.Config.Env[]; (test("^LANTERN_(AUTH_TOKENS|PEERS|PEER_DISCOVERY|NODE_ID)=")|not))) |
    [.Mounts[] | select(.Destination=="/run/lantern-config" and .Type=="bind" and .RW==false and
      (.Source==$material or .Source==("/host_mnt"+$material))) |
      {Destination,Kind:.Type,Name:.Source,RW}] as $read |
    [.Mounts[] | select(.Destination=="/state" or .Destination=="/var/lib/lantern-author") | {Destination,Kind:.Type,Name,RW}] as $write |
    [.Mounts[] | select(.Destination=="/var/lib/lantern-snapshot-spool") | {Destination,Kind:.Type,Name,RW}] as $scratch |
    select(($read|length)==1 and ($write|sort_by(.Destination))==[
      {Destination:"/state",Kind:"volume",Name:$state,RW:true},
      {Destination:"/var/lib/lantern-author",Kind:"volume",Name:$custody,RW:true}] and
      (if $receipt then $scratch==[]
       else $scratch==[{Destination:"/var/lib/lantern-snapshot-spool",Kind:"volume",Name:$spool,RW:true}] end)) |
    $read + ($scratch | map(.RW=false)) + (if $operation=="enrollment" then [] else $write end)
  ' <<<"$original")" || return 1
  # Reuse the admitted daemon-side source. Docker Desktop may give the stopped
  # Compose workload a /host_mnt spelling that direct Docker create preserves.
  effective_material="$(jq -er '.[] | select(.Destination=="/run/lantern-config") | .Name' <<<"$author_mounts")" || return 1
  local -a mounts=(--mount "type=bind,source=$effective_material,target=/run/lantern-config,readonly")
  if [[ "$receipt" == false ]]; then
    mounts+=(--mount "type=volume,source=$spool_volume,target=/var/lib/lantern-snapshot-spool,readonly,volume-nocopy")
  fi
  if [[ "$operation" != enrollment ]]; then
    mounts+=(--mount "type=volume,source=$state_volume,target=/state,volume-nocopy"
      --mount "type=volume,source=$author_volume,target=/var/lib/lantern-author,volume-nocopy")
  fi
  author_command="$(printf '%s\n' "$@" | jq -Rsc 'split("\n")[:-1]')" || return 1
  run_owned_compose_initializer "$project" "$image" "$owner" compose-author-preparer "$member-author-$operation" 300 validate_owned_compose_author_preparer \
    --network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges:true --pids-limit=64 \
    --log-driver=json-file --log-opt max-size=1m --log-opt max-file=1 \
    "${mounts[@]}" --entrypoint /app/lantern "$image" "$@"
}

validate_owned_compose_author_preparer() {
  jq -e --argjson mounts "$author_mounts" --argjson command "$author_command" --argjson source "$original" '
    .Config.Entrypoint==["/app/lantern"] and .Config.Cmd==$command and (.Config.Env|sort)==($source.Config.Env|sort) and
    .HostConfig.NetworkMode=="none" and .HostConfig.ReadonlyRootfs==true and .HostConfig.PidsLimit==64 and
    .HostConfig.CapDrop==["ALL"] and (.HostConfig.CapAdd|length)==0 and
    .HostConfig.SecurityOpt==["no-new-privileges:true"] and
    .HostConfig.LogConfig=={Type:"json-file",Config:{"max-size":"1m","max-file":"1"}} and
    ((.HostConfig.VolumesFrom//[])==[]) and ((.HostConfig.Tmpfs//{})=={}) and
    ([.Mounts[] | {Destination,Kind:.Type,Name:(if .Type=="bind" then .Source else .Name end),RW}] | sort_by(.Destination))==
      ($mounts | sort_by(.Destination))
  ' <<<"$initialized" >/dev/null
}

owned_compose_author_genesis() {
  python3 -B - "$1" <<'PY'
import hashlib
import json
from pathlib import Path
import sys

root = Path(sys.argv[1]).resolve(strict=True)
digests = {}
for kind, name in (("certificate", "data-author-genesis-certificate.bin"), ("roster", "data-author-genesis-roster.json")):
    first = None
    for member in range(3):
        path = root / f"lantern-{member}" / name
        if path.resolve(strict=True) != path or not path.is_file():
            raise ValueError("genesis artifact is outside this node's original configuration")
        with path.open("rb") as stream:
            raw = stream.read((256 << 10) + 1)
        if not 0 < len(raw) <= 256 << 10 or first is not None and first != raw:
            raise ValueError("genesis artifacts are missing, oversized or differ among nodes")
        first = raw
    digests[f"{kind}_sha256"] = hashlib.sha256(first).hexdigest()
print(json.dumps(digests, separators=(",", ":")))
PY
}

validate_owned_compose_volume_initializer() {
  jq -e --argjson expected "$expected_mounts" --arg runtime_owner "$volume_runtime_owner" --arg count "$expected_count" '
    .Config.Entrypoint==["/bin/sh"] and (.Config.Cmd|length)==5 and .Config.Cmd[0]=="-c" and
    .Config.Cmd[2]=="fixture" and .Config.Cmd[3]==$runtime_owner and .Config.Cmd[4]==$count and
    .HostConfig.NetworkMode=="none" and .HostConfig.ReadonlyRootfs==true and
    (.HostConfig.CapDrop|sort)==["ALL"] and
    (.HostConfig.CapAdd|type)=="array" and
    (.HostConfig.CapAdd|map(ltrimstr("CAP_"))|sort)==["CHOWN","DAC_READ_SEARCH"] and
    (.Mounts|map({Name,Destination,RW,Type})|sort_by(.Destination))==($expected|sort_by(.Destination))
  ' <<<"$initialized" >/dev/null
}

# The stat probe inherits the image environment, including the graph directory
# declared by the production Dockerfile. Only that exact data path is allowed.
validate_bind_probe_environment() {
  jq -e '
    type=="array" and all(.[];
      type=="string" and (.=="LANTERN_DATA_DIR=/var/lib/lantern/runtime/graph" or
        test("^(PATH|LANTERN_DEFAULT_TTL_SECONDS|LANTERN_PORT|LANTERN_METRICS_ADDR|LANTERN_LOG_FORMAT|LANTERN_LOG_LEVEL|LANTERN_VERSION|LANTERN_COMMIT)=")) and
      ((contains("\r") or contains("\n") or contains("\u0000"))|not)) and
    (map(split("=")[0])|unique|length)==length
  ' >/dev/null
}

# Structural admission for the one measurement-only writable bind. A complete
# original-first directory proof, not this shape check, admits its Source.
validate_owned_compose_heap_mount() {
  [[ -n "${heap_source:-}" ]] || return 0
  jq -e --arg source "$heap_source" '
    [.HostConfig.Mounts[]|select(.Type=="bind")] as $requests |
    [.Mounts[]|select(.Destination=="/run/lantern-bench-heap")] as $effective |
    ($requests[0]|keys|sort) as $keys |
    ($requests|length)==1 and ($effective|length)==1 and
    ($keys==["BindOptions","Source","Target","Type"] or $keys==["BindOptions","ReadOnly","Source","Target","Type"]) and
    ($requests[0].Source|type)=="string" and ($requests[0].Source|startswith("/")) and
    $requests[0].Target=="/run/lantern-bench-heap" and
    (($requests[0]|has("ReadOnly")|not) or $requests[0].ReadOnly==false) and
    ($requests[0].BindOptions=={Propagation:"rprivate"} or $requests[0].BindOptions=={Propagation:"rprivate",CreateMountpoint:false}) and
    ($effective[0]|keys|sort)==["Destination","Mode","Propagation","RW","Source","Type"] and
    $effective[0].Type=="bind" and ($effective[0].Source|type)=="string" and
    ($effective[0].Source|startswith("/")) and $effective[0].RW==true and
    ($effective[0].Mode=="" or $effective[0].Mode=="rw") and $effective[0].Propagation=="rprivate" and
    (.Mounts|length)==6
  '
}

owned_compose_heap_root() {
  python3 - "${LANTERN_BENCH_HEAP_CONTROL_ROOT:-}" "${OUTDIR:-}" "$owner" <<'PY'
import os, pathlib, stat, sys
root, out, owner = sys.argv[1:]
uid, gid = map(int, owner.split(':'))
path = pathlib.Path(root)
if not root or not out or not path.is_absolute() or str(path.resolve()) != root or path != pathlib.Path(out).resolve() / 'heap-control-evidence':
    raise SystemExit(1)
if any(ord(c) < 32 or ord(c) == 127 or c in ',"' for c in root):
    raise SystemExit(1)
for directory in (path, *(path / ('lantern-' + str(i)) for i in range(3))):
    info = directory.lstat()
    if not stat.S_ISDIR(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o700 or info.st_uid != uid or info.st_gid != gid or directory.resolve() != directory:
        raise SystemExit(1)
if {p.name for p in path.iterdir()} != {'lantern-0', 'lantern-1', 'lantern-2'} or any(any(p.iterdir()) for p in path.iterdir()):
    raise SystemExit(1)
print(root)
PY
}

validate_owned_compose_security_initializer() {
  local heap_identity_validated=false ntp_identity_validated=false
  validate_owned_compose_heap_mount <<<"$initialized" >/dev/null || return 1
  if [[ "${LOCAL_TIME_ACTIVE:-0}" == 1 ]]; then
    local_time_ntp_admit "${service%-security-init}" initializer <<<"$initialized" || return 1
    ntp_identity_validated=true
  fi
  if [[ -n "${heap_source:-}" ]]; then
    printf '%s\n' "$initialized" | owned_compose_heap_controller bind-clone-before \
      --directory "$heap_root" --service "${service%-security-init}" || return 1
    heap_identity_validated=true
  fi
  printf '%s\n%s\n' "$original" "$initialized" |
    jq -se --arg heap_source "${heap_source:-}" '
      def readonly_binds:
        type=="array" and length==2 and
        all(.[]; type=="string" and ((contains("\r") or contains("\n") or contains("\u0000"))|not) and
          (split(":")|length==3 and (.[0]|startswith("/")))) and
        (map(split(":")|.[1:])|sort)==[["/etc/ntp.conf","ro"],["/run/lantern-config","ro"]];
      def nocopy_volumes:
        type=="array" and length==3 and (map(.Target)|sort)==["/data","/state","/var/lib/lantern-author"] and
        all(.[]; type=="object" and (keys|sort)==["Source","Target","Type","VolumeOptions"] and
          .Type=="volume" and (.Source|type)=="string" and (.Source|test("^[A-Za-z0-9][A-Za-z0-9_.-]+$")) and
          .VolumeOptions=={NoCopy:true});
      def initializer_mounts:
        if $heap_source=="" then nocopy_volumes else
          type=="array" and length==4 and ([.[]|select(.Type=="volume")]|nocopy_volumes) and
          ([.[]|select(.Type=="bind")]|length)==1 end;
      def requests: map(if $heap_source!="" and .Type=="bind" and .Target=="/run/lantern-bench-heap" then del(.Source) else . end)|sort_by(.Target);
      .[0] as $original | .[1] |
      .Config.Entrypoint==["/app/lantern"] and .Config.Cmd==["init-security","--data-author"] and
      .Config.WorkingDir==$original.Config.WorkingDir and .HostConfig.NetworkMode==$original.HostConfig.NetworkMode and
      .Config.User==$original.Config.User and .Image==$original.Image and
      .Config.Labels["com.docker.compose.project"]==$original.Config.Labels["com.docker.compose.project"] and
      .Config.Labels["com.docker.compose.service"]==$original.Config.Labels["com.docker.compose.service"] and
      .State.Status=="created" and .State.Running==false and
      $original.State.Status=="created" and $original.State.Running==false and
      ($original.HostConfig.Binds|readonly_binds) and (.HostConfig.Binds|readonly_binds) and
      ($original.HostConfig.Mounts|initializer_mounts) and (.HostConfig.Mounts|initializer_mounts) and
      (.HostConfig.Mounts|requests)==($original.HostConfig.Mounts|requests) and
      (.Config.Env|sort)==([$original.Config.Env[] |
        select((startswith("LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE=") or startswith("LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE="))|not)]|sort)' >/dev/null || return 1
  if [[ -n "${heap_source:-}" ]]; then
    printf '%s\n%s\n' "$original" "$initialized" | jq -se '
      (.[0].Mounts|map(select(.Destination=="/run/lantern-bench-heap")|del(.Source)))==
      (.[1].Mounts|map(select(.Destination=="/run/lantern-bench-heap")|del(.Source)))' >/dev/null || return 1
  fi
  if printf '%s\n%s\n' "$original" "$initialized" |
    jq -se --arg heap_source "${heap_source:-}" --argjson ntp_proved "$ntp_identity_validated" '
      def mounts: map(if ($heap_source!="" and .Destination=="/run/lantern-bench-heap") or ($ntp_proved and .Destination=="/etc/ntp.conf") then del(.Source) else . end)|sort_by(.Destination);
      .[0] as $original | .[1] | (.Mounts|mounts)==($original.Mounts|mounts)' >/dev/null; then
    return 0
  fi
  prove_owned_compose_bind_identity
}

# Only this fixed metadata command may observe a not-yet-proven Source pair.
# It has no native initialization, credentials, network or writable mount.
validate_owned_compose_bind_probe() {
  jq -e --arg image "$image" --argjson plan "$bind_proof_plan" --argjson environment "$bind_probe_environment" --argjson targets "$bind_probe_targets" '
    .Config.Image==$image and
    .Config.Entrypoint==["/bin/busybox"] and
    .Config.Cmd==(["stat","-c","%d:%i:%F"]+$targets) and
    (.Config.Env|sort)==($environment|sort) and
    .HostConfig.NetworkMode=="none" and .HostConfig.ReadonlyRootfs==true and
    .HostConfig.Privileged==false and .HostConfig.AutoRemove==false and
    .HostConfig.CapDrop==["ALL"] and (.HostConfig.CapAdd==null or .HostConfig.CapAdd==[]) and
    .HostConfig.SecurityOpt==["no-new-privileges:true"] and
    .HostConfig.Memory==33554432 and .HostConfig.NanoCpus==250000000 and .HostConfig.PidsLimit==16 and
    (.HostConfig.Binds==null or .HostConfig.Binds==[]) and
    (.HostConfig.Mounts|type)=="array" and (.HostConfig.Mounts|length)==(2*($plan|length)) and
    (.HostConfig.VolumesFrom==null or .HostConfig.VolumesFrom==[]) and
    (.HostConfig.Tmpfs==null or .HostConfig.Tmpfs=={}) and
    (.Config.Volumes==null or .Config.Volumes=={}) and
    (.HostConfig.Devices==null or .HostConfig.Devices==[]) and
    (.HostConfig.DeviceRequests==null or .HostConfig.DeviceRequests==[]) and
    (.HostConfig.DeviceCgroupRules==null or .HostConfig.DeviceCgroupRules==[]) and
    .HostConfig.PidMode=="" and .HostConfig.UTSMode=="" and .HostConfig.UsernsMode=="" and
    .HostConfig.PublishAllPorts==false and (.HostConfig.PortBindings==null or .HostConfig.PortBindings=={}) and
    .HostConfig.RestartPolicy=={Name:"no",MaximumRetryCount:0} and
    (.Mounts|type)=="array" and (.Mounts|length)==(2*($plan|length))
  ' <<<"$initialized" >/dev/null || return 1
  # Each actual target remains tied to its requested pair even when Desktop
  # resolves both requests to the same effective source. No third path is valid.
  jq -e --argjson plan "$bind_proof_plan" '
    . as $probe |
    all(range(0;$plan|length); . as $i | $plan[$i] as $pair |
      all(["original","clone"][]; . as $side | ("/proof/"+$side+"-"+($i|tostring)) as $target |
        [$probe.Mounts[]|select(.Destination==$target)] as $mounts |
        [$probe.HostConfig.Mounts[]|select(.Target==$target)] as $requests |
        ($mounts|length)==1 and ($mounts[0]|keys|sort)==["Destination","Mode","Propagation","RW","Source","Type"] and
        $mounts[0].Type=="bind" and $mounts[0].RW==false and ($mounts[0].Mode=="" or $mounts[0].Mode=="ro") and $mounts[0].Propagation=="rprivate" and
        ($mounts[0].Source==$pair.original_source or $mounts[0].Source==$pair.clone_source) and
        ($requests|length)==1 and ($requests[0]|keys|sort)==["BindOptions","ReadOnly","Source","Target","Type"] and
        $requests[0].Type=="bind" and $requests[0].ReadOnly==true and
        ($requests[0].Source==$pair.original_source or $requests[0].Source==$pair.clone_source) and
        ($requests[0].BindOptions=={Propagation:"rprivate"} or $requests[0].BindOptions=={Propagation:"rprivate",CreateMountpoint:false})))
  ' <<<"$initialized" >/dev/null
}

retain_owned_compose_bind_probe() {
  local probe_private="$1" identity_output="$bind_proof_directory/identity.json"
  # Heap consumers independently reparse the raw stat bytes; keep this legacy
  # convenience value only in the probe's temporary scratch, not its binder.
  if [[ "${heap_directory_proof:-false}" == true ]]; then identity_output="$probe_private/identity.json"; fi
  [[ -n "$bind_proof_directory" && -d "$bind_proof_directory" ]] || return 1
  cp "$probe_private/created.json" "$bind_proof_directory/probe-created.json" &&
    cp "$probe_private/completed.json" "$bind_proof_directory/probe-completed.json" &&
    cp "$probe_private/start.log" "$bind_proof_directory/probe-output.log" &&
    cp "$probe_private/wait.log" "$bind_proof_directory/probe-wait.log" || return 1
  jq -Rse --argjson plan "$bind_proof_plan" '
    select(length<=4096) | split("\n") as $raw |
    select($raw[-1]=="" and ($raw|length)==(1+2*($plan|length))) | $raw[0:-1] |
    map(capture("^(?<device>[1-9][0-9]*):(?<inode>[1-9][0-9]*):(?<type>directory|regular file)$")) as $values |
    select(($values|length)==(2*($plan|length))) |
    select(all(range(0;$plan|length); . as $i |
      $values[2*$i]==$values[2*$i+1] and $values[2*$i].type==$plan[$i].expected_type)) |
    {schema:1,identity:"same-effective-daemon-mount-object",values:$values}
  ' "$probe_private/start.log" > "$identity_output"
}

# Fixed stat execution shared by the existing RO producer and the original-first
# measurement directory producer. No new command/profile/source fallback.
execute_owned_compose_bind_probe() {
  bind_probe_targets="$(jq -c '[range(0;length)|. as $i|("/proof/original-"+($i|tostring)),("/proof/clone-"+($i|tostring))]' <<<"$bind_proof_plan")" || return 1
  local pair_index=0 source_pair target
  while IFS= read -r source_pair; do
    proof_mounts+=("--mount=type=bind,source=$(jq -er '.original_source' <<<"$source_pair"),target=/proof/original-$pair_index,readonly,bind-propagation=rprivate")
    proof_mounts+=("--mount=type=bind,source=$(jq -er '.clone_source' <<<"$source_pair"),target=/proof/clone-$pair_index,readonly,bind-propagation=rprivate")
    pair_index=$((pair_index+1))
  done < <(jq -c '.[]' <<<"$bind_proof_plan")
  while IFS= read -r target; do proof_targets+=("$target"); done < <(jq -r '.[]' <<<"$bind_probe_targets")
  run_owned_compose_initializer "$project" "$image" "$owner" compose-bind-identity-probe "${original_service}-bind-proof" 100 validate_owned_compose_bind_probe \
    --network none --read-only --cap-drop ALL --security-opt no-new-privileges:true --memory 32m --cpus 0.25 --pids-limit 16 \
    "${proof_mounts[@]}" --entrypoint /bin/busybox "$image" stat -c '%d:%i:%F' "${proof_targets[@]}" || return "$?"
}

owned_compose_heap_controller() {
  python3 -B "$(dirname "${BASH_SOURCE[0]}")/capture/heap_control.py" "$@"
}

# Each original proves its own host/daemon representation before ANY native
# security initializer. A later clone cannot add a path or request a new probe.
prove_owned_compose_heap_identity() {
  local original_service="$service" bind_proof_directory bind_proof_plan bind_probe_environment bind_probe_targets
  local original_id daemon_before daemon_after fresh heap_directory_proof=true
  local -a proof_mounts=() proof_targets=()
  bind_proof_directory="${heap_root%/*}/heap-mount-staging/$service"
  original_id="$(jq -er '.Id|select(test("^[0-9a-f]{64}$"))' <<<"$original")" || return 1
  daemon_before="$(docker info --format '{{.ID}}')" || return 1
  [[ -n "$daemon_before" && "$daemon_before" != *$'\n'* ]] || return 1
  bind_proof_plan="$(printf '%s\n' "$original" | owned_compose_heap_controller bind-original-before \
    --directory "$heap_root" --service "$service" --daemon-id "$daemon_before")" || return 1
  if [[ "$(jq -er 'length' <<<"$bind_proof_plan")" != 0 ]]; then
    docker image inspect --format '{{json .Config.Env}}' "$image" > "$bind_proof_directory/image-environment.json" || return 1
    chmod 600 "$bind_proof_directory/image-environment.json" || return 1
    bind_probe_environment="$(cat "$bind_proof_directory/image-environment.json")"
    validate_bind_probe_environment <<<"$bind_probe_environment" || return 1
    execute_owned_compose_bind_probe || return "$?"
  fi
  fresh="$(docker inspect --format '{{json .}}' "$original_id")" || return 1
  printf '%s\n%s\n' "$original" "$fresh" | jq -se '
    def fingerprint: {Id,Name,Image,Config,HostConfig,Mounts:(.Mounts|sort_by(.Destination))};
    (.[0]|fingerprint)==(.[1]|fingerprint) and all(.[]; .State.Status=="created" and .State.Running==false)' >/dev/null || return 1
  daemon_after="$(docker info --format '{{.ID}}')" || return 1
  [[ "$daemon_before" == "$daemon_after" ]] || return 1
  printf '%s\n' "$fresh" | owned_compose_heap_controller bind-original-after \
    --directory "$heap_root" --service "$service" --daemon-id "$daemon_after"
}

prove_owned_compose_bind_identity() {
  local bind_proof_plan bind_proof_directory bind_probe_environment bind_probe_targets original_id clone_id original_service daemon_before daemon_after original_after clone_after
  local -a proof_mounts=() proof_targets=()
  original_service="$(jq -er '.Config.Labels["com.docker.compose.service"]|select(type=="string" and test("^lantern-[012]$"))' <<<"$original")" || return 1
  bind_proof_plan="$(printf '%s\n%s\n%s\n' "$original" "$initialized" "$configuration" |
    jq -sec --arg service "$original_service" --argjson heap_proved "${heap_identity_validated:-false}" --argjson ntp_proved "${ntp_identity_validated:-false}" '
      def source: type=="string" and startswith("/") and length>1 and
        ((contains(",") or contains("\""))|not) and (explode|all(.>=32 and .!=127));
      .[0] as $original | .[1] as $clone | .[2].services[$service].volumes as $declared |
      ($original.Mounts|sort_by(.Destination)) as $left | ($clone.Mounts|sort_by(.Destination)) as $right |
      if ($left|type)!="array" or ($right|type)!="array" or ($left|length)!=($right|length) or
        ($left|map(.Destination)|unique|length)!=($left|length) or ($right|map(.Destination)|unique|length)!=($right|length)
      then error("mount membership differs") else . end |
      [range(0;$left|length)|. as $i|$left[$i] as $a|$right[$i] as $c|
        if $a==$c then empty elif (($heap_proved and $a.Destination=="/run/lantern-bench-heap") or ($ntp_proved and $a.Destination=="/etc/ntp.conf")) and
          $c.Destination==$a.Destination and ($a|del(.Source))==($c|del(.Source)) then empty else
          (if $a.Destination=="/run/lantern-config" then "directory" elif $a.Destination=="/etc/ntp.conf" then "regular file" else error("unsupported proof destination") end) as $type |
          [$declared[]|select(.type=="bind" and .read_only==true and .target==$a.Destination)] as $intent |
          if $a.Type!="bind" or $a.RW!=false or ($a|del(.Source))!=($c|del(.Source)) or
            ($a.Source|source|not) or ($c.Source|source|not) or ($intent|length)!=1 or
            ($intent[0].source!=$a.Source and $intent[0].source!=$c.Source)
          then error("unproved bind shape or declared source") else
            {destination:$a.Destination,declared_source:$intent[0].source,original_source:$a.Source,clone_source:$c.Source,expected_type:$type}
          end
        end] | if length>=1 and length<=2 then . else error("unsupported proof pair count") end
    ')" || return 1
  umask 077
  bind_proof_directory="$(mktemp -d "${TMPDIR:-/tmp}/lantern-bind-proof.XXXXXXXX")" || return 1
  printf '%s\n' "$bind_proof_plan" > "$bind_proof_directory/requested-pairs.json" || return 1
  echo "read-only bind proof private evidence retained at $bind_proof_directory" >&2 || return 1
  original_id="$(jq -er '.Id|select(test("^[0-9a-f]{64}$"))' <<<"$original")" || return 1
  clone_id="$(jq -er '.Id|select(test("^[0-9a-f]{64}$"))' <<<"$initialized")" || return 1
  [[ "$original_id" != "$clone_id" ]] || return 1
  initializer_command docker inspect --format '{{json .}}' "$original_id" > "$bind_proof_directory/original-before.json" || return 1
  initializer_command docker inspect --format '{{json .}}' "$clone_id" > "$bind_proof_directory/clone-before.json" || return 1
  printf '%s\n%s\n%s\n%s\n' "$original" "$(cat "$bind_proof_directory/original-before.json")" "$initialized" "$(cat "$bind_proof_directory/clone-before.json")" |
    jq -se 'def fingerprint: {Id,Name,Image,Config,HostConfig,Mounts:(.Mounts|sort_by(.Destination))};
      (.[0]|fingerprint)==(.[1]|fingerprint) and (.[2]|fingerprint)==(.[3]|fingerprint) and
      all(.[]; .State.Status=="created" and .State.Running==false)' >/dev/null || return 1
  initializer_command docker info --format '{{.ID}}' > "$bind_proof_directory/daemon-before" || return 1
  daemon_before="$(cat "$bind_proof_directory/daemon-before")"; [[ -n "$daemon_before" && "$daemon_before" != *$'\n'* ]] || return 1
  initializer_command docker image inspect --format '{{json .Config.Env}}' "$image" > "$bind_proof_directory/image-environment.json" || return 1
  bind_probe_environment="$(cat "$bind_proof_directory/image-environment.json")"
  validate_bind_probe_environment <<<"$bind_probe_environment" || return 1
  execute_owned_compose_bind_probe || return "$?"
  initializer_command docker inspect --format '{{json .}}' "$original_id" > "$bind_proof_directory/original-after.json" || return 1
  initializer_command docker inspect --format '{{json .}}' "$clone_id" > "$bind_proof_directory/clone-after.json" || return 1
  initializer_command docker info --format '{{.ID}}' > "$bind_proof_directory/daemon-after" || return 1
  daemon_after="$(cat "$bind_proof_directory/daemon-after")"; [[ "$daemon_before" == "$daemon_after" ]] || return 1
  original_after="$(cat "$bind_proof_directory/original-after.json")"; clone_after="$(cat "$bind_proof_directory/clone-after.json")"
  printf '%s\n%s\n%s\n%s\n' "$original" "$original_after" "$initialized" "$clone_after" |
    jq -se 'def fingerprint: {Id,Name,Image,Config,HostConfig,Mounts:(.Mounts|sort_by(.Destination))};
      (.[0]|fingerprint)==(.[1]|fingerprint) and (.[2]|fingerprint)==(.[3]|fingerprint) and
      all(.[]; .State.Status=="created" and .State.Running==false)' >/dev/null || return 1
  local snapshot
  for snapshot in original-before clone-before original-after clone-after; do
    jq -Sc '{Id,Name,Image,Config,HostConfig,Mounts:(.Mounts|sort_by(.Destination))}' "$bind_proof_directory/$snapshot.json" > "$bind_proof_directory/$snapshot.fingerprint.json" || return 1
  done
  jq -n --arg original "$original_id" --arg clone "$clone_id" --arg daemon "$daemon_before" --argjson pairs "$bind_proof_plan" --slurpfile identity "$bind_proof_directory/identity.json" \
    '{schema:1,status:"PASS",identity:"same-effective-daemon-mount-object",original_id:$original,clone_id:$clone,daemon_id:$daemon,pairs:$pairs,physical_identity:$identity[0],
      fingerprints:["original-before.fingerprint.json","clone-before.fingerprint.json","original-after.fingerprint.json","clone-after.fingerprint.json"]}' > "$bind_proof_directory/proof.json"
}

# Every service is verified before any native initialization. Each clone uses
# the same current JSON, nonroot UID, private network and exact read-only mounts.
initialize_owned_compose_security() {
  local project="$1" image="$2" owner="$3"
  shift 3
  [[ -n "$project" && "$project" == "${COMPOSE_PROJECT_NAME:-}" && "$image" =~ ^sha256:[0-9a-f]{64}$ && "$owner" =~ ^[1-9][0-9]*:[0-9]+$ ]] || return 1
  local configuration layout service container original network binding index=0 heap_root="" heap_source="" heap_label
  local -a originals=() mounts=() time_arguments=()
  if [[ "${LANTERN_BENCH_RETAINED_HEAP:-0}" == "1" ]]; then
    heap_label="$(docker image inspect --format '{{if .Config.Labels}}{{index .Config.Labels "io.lantern.bench-heap.protocol"}}{{end}}' "$image")" || return 1
    [[ "$heap_label" == "symmetric_post_gc_2_v1" ]] || return 1
    heap_root="$(owned_compose_heap_root)" || return 1
  elif [[ "${LANTERN_BENCH_RETAINED_HEAP:-0}" != "0" ]]; then
    return 1
  fi
  configuration="$(LANTERN_IMAGE="$image" docker compose "$@" config --format json)" || return 1
  layout="$(owned_compose_volume_layout "$project" "$owner" <<<"$configuration")" || return 1
  [[ "$(jq -er '.count' <<<"$layout")" == 9 ]] || return 1
  jq -e --arg image "$image" '
    [.services|to_entries[]|select(.key|test("^lantern-[012]$"))|.value] |
    length==3 and all(.[]; .image==$image and .environment.LANTERN_AUTH_MODE=="oidc" and
      .environment.LANTERN_RECEIPT_MODE=="restart" and (.environment|has("LANTERN_NODE_ID")|not) and
      .environment.LANTERN_DATA_DIR=="/state/graph" and .environment.LANTERN_DATA_AUTHOR_CUSTODY_FILE=="/var/lib/lantern-author/custody.json" and
      .environment.LANTERN_DATA_AUTHOR_GENESIS_CERTIFICATE_FILE=="/run/lantern-config/data-author-genesis-certificate.bin" and
      .environment.LANTERN_DATA_AUTHOR_GENESIS_ROSTER_FILE=="/run/lantern-config/data-author-genesis-roster.json" and
      (.environment.LANTERN_SECURITY_CONFIG_JSON|type)=="string" and (.environment.LANTERN_SECURITY_CONFIG_JSON|length)>0 and
      all(.volumes[]|select(.type=="volume"); .volume.nocopy==true))
  ' <<<"$configuration" >/dev/null || return 1
  for service in lantern-0 lantern-1 lantern-2; do
    heap_source=""; [[ -z "$heap_root" ]] || heap_source="$heap_root/$service"
    container="$(docker compose "$@" ps -aq "$service")" || return 1
    [[ "$container" =~ ^[0-9a-f]{12,64}$ ]] || return 1
    original="$(docker inspect --format '{{json .}}' "$container")" || return 1
    validate_owned_compose_heap_mount <<<"$original" >/dev/null || return 1
    if [[ "${LOCAL_TIME_ACTIVE:-0}" == 1 ]]; then local_time_assert_route <<<"$original" || return 1; fi
    printf '%s\n%s\n' "$original" "$configuration" |
      jq -se --arg project "$project" --arg service "$service" --arg image "$image" --arg owner "$owner" --arg heap_source "$heap_source" '
        .[0] as $original | .[1] as $configuration | $configuration.services[$service].environment as $settings |
        [$configuration.services[$service].volumes[]|select(.type=="volume")|. as $mount|
          {Type:"volume",Source:$configuration.volumes[$mount.source].name,Target:$mount.target,VolumeOptions:{NoCopy:true}}] as $volumes |
        (if $heap_source=="" then [] else [$original.HostConfig.Mounts[]|select(.Type=="bind")] end) as $heap |
        ($volumes+$heap) as $requests |
        [$configuration.services[$service].volumes[]|select(.type=="bind" and .target=="/run/lantern-bench-heap")] as $declared_heap |
        (if $heap_source=="" then ($declared_heap|length)==0 else
          ($declared_heap|length)==1 and $declared_heap[0].source==$heap_source and
          (($declared_heap[0]|has("read_only")|not) or $declared_heap[0].read_only==false) and
          $declared_heap[0].bind=={create_host_path:false,propagation:"rprivate"} end) and
        $original.Config.Labels["com.docker.compose.project"]==$project and $original.Config.Labels["com.docker.compose.service"]==$service and
        $original.Config.User==$owner and $original.Image==$image and $original.State.Status=="created" and
        all($settings|to_entries[]|select(.value!=null); . as $entry | [$original.Config.Env[]|select(.==($entry.key+"="+$entry.value))]|length==1) and
        ($original.HostConfig.Binds|type)=="array" and ($original.HostConfig.Binds|length)==2 and
        all($original.HostConfig.Binds[]; type=="string" and length>0 and
          ((contains("\r") or contains("\n") or contains("\u0000"))|not) and
          (split(":")|length==3 and (.[0]|startswith("/")))) and
        ([$original.HostConfig.Binds[]|split(":")|.[1:]]|sort)==[["/etc/ntp.conf","ro"],["/run/lantern-config","ro"]] and
        all($volumes[]; (.Source|type)=="string" and (.Source|test("^[A-Za-z0-9][A-Za-z0-9_.-]+$"))) and
        ($original.HostConfig.Mounts|type)=="array" and
        ($original.HostConfig.Mounts|sort_by(.Target))==($requests|sort_by(.Target)) and
        ([$original.Mounts[]|select(.Type=="volume")|{Name,Target:.Destination,RW}]|sort_by(.Target))==
          ($volumes|map({Name:.Source,Target,RW:true})|sort_by(.Target)) and
        ($original.HostConfig.VolumesFrom==null or $original.HostConfig.VolumesFrom==[]) and
        ($original.HostConfig.Tmpfs==null or $original.HostConfig.Tmpfs=={}) and
        ($original.Config.Volumes==null or $original.Config.Volumes=={})
      ' >/dev/null || return 1
    if [[ -n "$heap_source" ]]; then prove_owned_compose_heap_identity || return "$?"; fi
    originals+=("$original")
  done
  for service in lantern-0 lantern-1 lantern-2; do
    heap_source=""; [[ -z "$heap_root" ]] || heap_source="$heap_root/$service"
    original="${originals[$index]}"
    network="$(jq -er '.HostConfig.NetworkMode|select(type=="string" and length>0)' <<<"$original")" || return 1
    # Replay the two read-only binds and declared NoCopy volumes separately.
    # Legacy volume binds can copy image ownership back over fresh empty roots.
    mounts=()
    while IFS= read -r binding; do mounts+=("--volume=$binding"); done < <(jq -r '.HostConfig.Binds[]' <<<"$original")
    while IFS= read -r binding; do mounts+=("--mount=$binding"); done < <(jq -r '.HostConfig.Mounts[]|
      if .Type=="volume" then "type=volume,source="+.Source+",target="+.Target+",volume-nocopy"
      else "type=bind,source="+.Source+",target="+.Target+",bind-propagation=rprivate" end' <<<"$original")
    time_arguments=()
    if [[ "${LOCAL_TIME_ACTIVE:-0}" == 1 ]]; then
      time_arguments=(--add-host "time.asia.apple.com:$LOCAL_TIME_FIXTURE_IP" --label io.lantern.bench-time.profile=bench_local_udp_v1)
    fi
    run_owned_compose_initializer "$project" "$image" "$owner" compose-security-initializer "${service}-security-init" 900 validate_owned_compose_security_initializer \
      --network "$network" "${time_arguments[@]}" "${mounts[@]}" --entrypoint /app/lantern "$image" init-security --data-author || return "$?"
    index=$((index + 1))
  done
}
