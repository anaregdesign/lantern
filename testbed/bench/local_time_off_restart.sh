#!/usr/bin/env bash
# One OFF/GraphOnly lifecycle diagnostic. run.sh owns the cohort and cleanup.
off_restart_workload() {
  local id="$1" service="$2" status="$3" mode="$4" raw
  [[ "$id" =~ ^[0-9a-f]{64}$ ]] || return 1
  raw="$(docker inspect --format '{{json .}}' "$id")" || return 1
  local_time_assert_route <<<"$raw" || return 1
  jq -ceS --arg id "$id" --arg service "$service" --arg status "$status" --arg mode "$mode" \
    --arg project "$COMPOSE_PROJECT_NAME" --arg ref "$receipt_image_ref" \
    --arg user "$runtime_owner" --arg cpuset "${LANTERN_BENCH_CPUSET:-}" '
    select(.Id==$id and .Config.Image==$ref and .Config.User==$user and .HostConfig.CpusetCpus==$cpuset and
      .Config.Labels["com.docker.compose.project"]==$project and
      .Config.Labels["com.docker.compose.service"]==$service and
      .Config.Labels["com.docker.compose.oneoff"]=="False" and
      .Config.Entrypoint==["/app/lantern"] and (.Config.Cmd==null or .Config.Cmd==[]) and
      .State.Status==$status and .State.Running==($status=="running") and
      .RestartCount==0 and .State.OOMKilled==false and .State.ExitCode==0 and
      ((.HostConfig.PortBindings // {})|length)==0 and .HostConfig.PublishAllPorts==false and
      ([.Config.Env[] | select(startswith("LANTERN_PEER_MEMBERSHIP_MODE="))]==["LANTERN_PEER_MEMBERSHIP_MODE="+$mode]) and
      ([.Config.Env[] | select(startswith("LANTERN_AUTH_MODE="))]==["LANTERN_AUTH_MODE=off"]) and
      ([.Config.Env[] | select(startswith("LANTERN_RECEIPT_MODE="))] | .==[] or .==["LANTERN_RECEIPT_MODE=graph-only"])) |
    {Mounts:(.Mounts|sort_by(.Destination)),
     Env:(.Config.Env|map(select(startswith("LANTERN_PEER_MEMBERSHIP_MODE=")|not))|sort)}' <<<"$raw"
}

off_restart_rpc() {
  local id="$1" method="$2" body="$3"
  docker exec "$id" wget -qO- -T 2 --header 'Content-Type: application/json' \
    --header 'Connect-Protocol-Version: 1' --post-data "$body" "http://127.0.0.1:6380/$method"
}

off_restart_health() {
  off_restart_rpc "$1" grpc.health.v1.Health/Check '{}' |
    jq -e '.status=="SERVING" or .status=="SERVING_STATUS_SERVING"' >/dev/null
}

off_restart_origin() {
  off_restart_rpc "$1" graph.v1.LanternService/GetReplicationStatus '{}' |
    jq -er 'select(.enabled==true) | .nodeId | select(test("^[0-9a-f]{32}$") and .!="00000000000000000000000000000000")'
}

off_restart_fixture_progress() {
  jq -cen --argjson before "$1" --argjson after "$2" '
    def valid: .schema==1 and .protocol=="lantern_bench_ntp_fixture_v1" and (.pid|type=="number" and .>0) and
      (.start_nonce|type=="string" and test("^[0-9a-f]{64}$")) and .clock_failure==0 and
      (.elapsed_ns|type=="number" and .>=0) and (.responses|type=="number" and .>=0) and
      (.requests|type=="number" and .>=0) and (.invalid|type=="number" and .>=0) and .requests>=.responses;
    select(($before|valid) and ($after|valid) and $after.start_nonce==$before.start_nonce and
      $after.pid==$before.pid and $after.elapsed_ns>$before.elapsed_ns and
      $after.responses>$before.responses and $after.requests>=$before.requests and $after.invalid==$before.invalid) |
    {before: $before, after: $after}'
}

run_local_time_off_restart() {
  [[ "${LANTERN_BENCH_LOCAL_TIME_MECHANISM:-0}" == 1 && "$SCENARIO_NAME" == search_qualification &&
     "$receipt_driver" == 0 && "$retained_heap" == 0 && "${KEEP_UP:-0}" == 0 && "${SKIP_UP:-0}" == 0 ]] || return 1
  local result="${LANTERN_BENCH_LOCAL_TIME_RESULT:-}" service=lantern-0
  local original replacement config_before config_after genesis raw elapsed ready=0 started
  local source_before source_after progress peers index
  local -a members=() origins=()
  [[ "$result" == /* && ! -e "$result" && ! -L "$result" ]] || return 1
  local_time_capture pre || return 1
  for index in 0 1 2; do
    members[$index]="${receipt_container_ids[$index]}"
    off_restart_health "${members[$index]}" || return 1
    origins[$index]="$(off_restart_origin "${members[$index]}")" || return 1
  done
  [[ "${origins[0]}" != "${origins[1]}" && "${origins[0]}" != "${origins[2]}" && "${origins[1]}" != "${origins[2]}" ]] || return 1
  original="${members[0]}"
  config_before="$(off_restart_workload "$original" "$service" running fresh)" || return 1
  local vertex='{"key":"off:compose-restart:sentinel","string":"restart-continuity"}'
  off_restart_rpc "$original" graph.v1.LanternService/PutVertex "{\"vertex\":$vertex,\"ifAbsent\":true}" |
    jq -e '.outcome=="PUT_OUTCOME_APPLIED_AND_LIVE"' >/dev/null || return 1
  source_before="$(local_time_status "$LOCAL_TIME_FIXTURE_ID" status)" || return 1
  [[ "$(docker compose "${COMPOSE_FILES[@]}" ps -q "$service")" == "$original" ]] || return 1
  docker stop --time 45 "$original" >/dev/null || return 1
  off_restart_workload "$original" "$service" exited fresh >/dev/null || return 1
  "$AUTHFIXTURE" -compose -restart-node "$service" -directory "$PEER_TLS_DIR" || return 1
  # Compose create has no --no-deps flag. Confirm the only selected service is independent.
  docker compose "${COMPOSE_FILES[@]}" config --format json |
    jq -e --arg service "$service" '.services[$service] | type=="object" and
      ((.depends_on // {})|length)==0 and ((.links // [])|length)==0 and
      ((.volumes_from // [])|length)==0' >/dev/null || return 1
  docker compose "${COMPOSE_FILES[@]}" create --force-recreate --no-build --pull never "$service" >/dev/null || return 1
  replacement="$(docker compose "${COMPOSE_FILES[@]}" ps -aq "$service")" || return 1
  [[ "$replacement" != "$original" ]] || return 1
  config_after="$(off_restart_workload "$replacement" "$service" created resume)" || return 1
  [[ "$config_before" == "$config_after" ]] || return 1
  genesis="$(owned_compose_author_genesis "$PEER_TLS_DIR")" || return 1
  [[ "$genesis" == "$(cat "$OUTDIR/native_author_genesis.json")" ]] || return 1
  docker start "$replacement" >/dev/null || return 1
  # Probe via the replacement container's loopback. The host relay's original destinations are fixed.
  started=$SECONDS
  while (( SECONDS - started < 75 )); do
    [[ "$(docker inspect --format '{{.State.Running}}' "$replacement")" == true ]] || return 1
    if off_restart_health "$replacement" 2>/dev/null; then ready=1; break; fi
    sleep 1
  done
  [[ "$ready" == 1 ]] || return 1
  elapsed=$((SECONDS - started))
  [[ "$(off_restart_workload "$replacement" "$service" running resume)" == "$config_before" ]] || return 1
  docker exec "$replacement" cat /etc/ntp.conf | cmp - "$OUTDIR/time-source-evidence/ntp.conf" || return 1
  [[ "$(off_restart_origin "$replacement")" == "${origins[0]}" ]] || return 1
  off_restart_rpc "$replacement" graph.v1.LanternService/GetVertex '{"key":"off:compose-restart:sentinel"}' |
    jq -e --argjson vertex "$vertex" '.vertex | {key,string}==$vertex' >/dev/null || return 1
  for index in 1 2; do
    [[ "$(docker compose "${COMPOSE_FILES[@]}" ps -q "lantern-$index")" == "${members[$index]}" ]] || return 1
    off_restart_workload "${members[$index]}" "lantern-$index" running fresh >/dev/null || return 1
    off_restart_health "${members[$index]}" || return 1
    [[ "$(off_restart_origin "${members[$index]}")" == "${origins[$index]}" ]] || return 1
  done
  raw="$(docker inspect --format '{{json .}}' "$LOCAL_TIME_FIXTURE_ID")" || return 1
  local_time_validate_fixture running <<<"$raw" || return 1
  local_time_network >/dev/null || return 1
  source_after="$(local_time_status "$LOCAL_TIME_FIXTURE_ID" status)" || return 1
  progress="$(off_restart_fixture_progress "$source_before" "$source_after")" || return 1
  peers="$(jq -cn --arg c1 "${members[1]}" --arg c2 "${members[2]}" --arg o1 "${origins[1]}" --arg o2 "${origins[2]}" \
    '[{service:"lantern-1",container:$c1,origin:$o1},{service:"lantern-2",container:$c2,origin:$o2}]')" || return 1
  jq -n --arg original "$original" --arg replacement "$replacement" --arg origin "${origins[0]}" \
    --arg image "$receipt_image_id" --arg commit "$receipt_image_commit" --arg tree "$EXPECTED_LANTERN_TREE" \
    --arg fixture "$LOCAL_TIME_FIXTURE_ID" --argjson progress "$progress" --argjson peers "$peers" \
    --argjson genesis "$genesis" --argjson elapsed "$elapsed" \
    '{schema:1,protocol:"bench_local_udp_off_restart_v1",source_kind:"controlled-local-udp",qualification:false,verdict:"pass",
      image_id:$image,source_commit:$commit,source_tree:$tree,service:"lantern-0",original_container:$original,
      resume_container:$replacement,origin:$origin,existing_mounts_preserved:true,initialization_repeated:false,
      sentinel_read_after_restart:true,health_probe:"container-loopback-connect",resume_elapsed_seconds:$elapsed,
      unaffected_peers:$peers,author_genesis:$genesis,fixture_container:$fixture,fixture_status:$progress}' |
    local_time_write_new "$OUTDIR/local_time_off_restart.json" || return 1
  local_time_write_new "$result" < "$OUTDIR/local_time_off_restart.json"
}
