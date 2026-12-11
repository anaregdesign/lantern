#!/usr/bin/env bash
# Keep the pinned UDP fixture running throughout an ordinary OIDC Receipt resume.
oidc_restart_identity() {
  local container="$1" service="$2" status="$3" raw
  [[ "$container" =~ ^[0-9a-f]{64}$ ]] || return 1
  raw="$(docker inspect --format '{{json .}}' "$container")" || return 1
  local_time_assert_route <<<"$raw" || return 1
  jq -ceS --arg id "$container" --arg service "$service" --arg project "$COMPOSE_PROJECT_NAME" \
    --arg image "$receipt_image_ref" --arg owner "$runtime_owner" --arg status "$status" \
    --arg cpuset "$LANTERN_BENCH_CPUSET" '
    def env($key; $value): [.Config.Env[] | select(startswith($key+"="))]==[$key+"="+$value];
    select(.Id==$id and .Config.Image==$image and .Config.User==$owner and .HostConfig.CpusetCpus==$cpuset and
      .Config.Labels["com.docker.compose.project"]==$project and .Config.Labels["com.docker.compose.service"]==$service and
      .Config.Labels["com.docker.compose.oneoff"]=="False" and
      .Config.Entrypoint==["/app/lantern"] and (.Config.Cmd==null or .Config.Cmd==[]) and
      .State.Status==$status and .State.Running==($status=="running") and
      .RestartCount==0 and .State.OOMKilled==false and .State.ExitCode==0 and
      ((.HostConfig.PortBindings // {})|length)==0 and .HostConfig.PublishAllPorts==false and
      env("LANTERN_AUTH_MODE";"oidc") and env("LANTERN_RECEIPT_MODE";"restart") and
      ([.Mounts[] | select(.Type=="volume" and .RW==true) | .Destination]|sort)==["/data","/state","/var/lib/lantern-author"]) |
    {Mounts:(.Mounts|sort_by(.Destination)),Env:(.Config.Env|sort)}' <<<"$raw"
}

run_local_time_oidc_restart() {
  [[ "${LANTERN_BENCH_LOCAL_TIME_MECHANISM:-0}" == 2 && "$SCENARIO_NAME" == receipt_admission_lookup &&
     "$receipt_driver" == 1 && "$retained_heap" == 0 && "${KEEP_UP:-0}" == 0 && "${SKIP_UP:-0}" == 0 ]] || return 1
  local result="${LANTERN_BENCH_LOCAL_TIME_RESULT:-}" service=lantern-0
  local identity original replacement genesis raw endpoints="" source_before source_after progress before_config
  local proof_file="$OUTDIR/local_time_oidc_receipt_before.json" started ready=0 elapsed index before
  local -a peer_identities=()
  [[ "$result" == /* && ! -e "$result" && ! -L "$result" ]] || return 1
  local_time_capture pre || return 1
  [[ -s "$OUTDIR/peer_tls_pre.json" && -x "$GOROUTINE_PROBE" ]] || return 1
  for index in 0 1 2; do
    peer_identities[$index]="$(oidc_restart_identity "${receipt_container_ids[$index]}" "lantern-$index" running)" || return 1
    endpoints+="https://localhost:${REPLICA_GRPC_PORTS[$index]},"
  done
  "$GOROUTINE_PROBE" restart-sentinel -stage record -ca-file "$PEER_TLS_DIR/ca.pem" \
    -endpoints "${endpoints%,}" -record "$proof_file" || return 1
  original="${receipt_container_ids[0]}"
  before_config="$(local_time_mechanism_config_digest)" || return 1
  source_before="$(local_time_status "$LOCAL_TIME_FIXTURE_ID" status)" || return 1
  [[ "$(docker compose "${COMPOSE_FILES[@]}" ps -q "$service")" == "$original" ]] || return 1
  docker stop --time 45 "$original" >/dev/null || return 1
  [[ "$(oidc_restart_identity "$original" "$service" exited)" == "${peer_identities[0]}" ]] || return 1
  "$AUTHFIXTURE" -compose -restart-node "$service" -directory "$PEER_TLS_DIR" || return 1
  [[ "$(local_time_mechanism_config_digest)" == "$before_config" ]] || return 1
  # Compose has no create --no-deps. Admit only the named independent service.
  docker compose "${COMPOSE_FILES[@]}" config --format json |
    jq -e --arg service "$service" '.services[$service] | type=="object" and
      ((.depends_on // {})|length)==0 and ((.links // [])|length)==0 and
      ((.volumes_from // [])|length)==0' >/dev/null || return 1
  docker compose "${COMPOSE_FILES[@]}" create --force-recreate --no-build --pull never "$service" >/dev/null || return 1
  replacement="$(docker compose "${COMPOSE_FILES[@]}" ps -aq "$service")" || return 1
  [[ "$replacement" != "$original" && "$(oidc_restart_identity "$replacement" "$service" created)" == "${peer_identities[0]}" ]] || return 1
  genesis="$(owned_compose_author_genesis "$PEER_TLS_DIR")" || return 1
  [[ "$genesis" == "$(cat "$OUTDIR/native_author_genesis.json")" ]] || return 1
  docker start "$replacement" >/dev/null || return 1
  started=$SECONDS
  while (( SECONDS - started < 75 )); do
    [[ "$(docker inspect --format '{{.State.Running}}' "$replacement")" == true ]] || return 1
    if "$GOROUTINE_PROBE" restart-sentinel -stage health -ca-file "$PEER_TLS_DIR/ca.pem" -container "$replacement" 2>/dev/null; then
      ready=1
      break
    fi
    sleep 1
  done
  [[ "$ready" == 1 ]] || return 1
  elapsed=$((SECONDS - started))
  [[ "$(oidc_restart_identity "$replacement" "$service" running)" == "${peer_identities[0]}" ]] || return 1
  docker exec "$replacement" cat /etc/ntp.conf | cmp - "$OUTDIR/time-source-evidence/ntp.conf" || return 1
  "$GOROUTINE_PROBE" restart-sentinel -stage resume -ca-file "$PEER_TLS_DIR/ca.pem" \
    -container "$replacement" -record "$proof_file" || return 1
  for index in 1 2; do
    identity="${receipt_container_ids[$index]}"
    [[ "$(docker compose "${COMPOSE_FILES[@]}" ps -q "lantern-$index")" == "$identity" &&
       "$(oidc_restart_identity "$identity" "lantern-$index" running)" == "${peer_identities[$index]}" ]] || return 1
  done
  raw="$(docker inspect --format '{{json .}}' "$LOCAL_TIME_FIXTURE_ID")" || return 1
  local_time_validate_fixture running <<<"$raw" || return 1
  local_time_network >/dev/null || return 1
  source_after="$(local_time_status "$LOCAL_TIME_FIXTURE_ID" status)" || return 1
  progress="$(local_time_fixture_progress "$source_before" "$source_after")" || return 1
  before="$(jq -ce '{policy,endpoints,receipt_sha256}' "$proof_file")" || return 1
  jq -n --arg original "$original" --arg replacement "$replacement" --arg image "$receipt_image_id" \
    --arg commit "$receipt_image_commit" --arg tree "$EXPECTED_LANTERN_TREE" --arg config "$before_config" \
    --arg fixture "$LOCAL_TIME_FIXTURE_ID" --argjson progress "$progress" --argjson before "$before" \
    --argjson genesis "$genesis" --argjson elapsed "$elapsed" \
    '{schema:1,protocol:"bench_local_udp_oidc_restart_v1",source_kind:"controlled-local-udp",qualification:false,verdict:"pass",
      image_id:$image,source_commit:$commit,source_tree:$tree,service:"lantern-0",original_container:$original,
      resume_container:$replacement,existing_mounts_preserved:true,initialization_repeated:false,
      existing_receipt_and_effect_verified:true,existing_endpoint_and_policy_verified:true,
      authenticated_transport:"verified-tls-h2-container-loopback",resume_elapsed_seconds:$elapsed,
      security_json_sha256:$config,author_genesis:$genesis,original_receipt:$before,fixture_container:$fixture,fixture_status:$progress}' |
    local_time_write_new "$OUTDIR/local_time_oidc_restart.json" || return 1
  local_time_write_new "$result" < "$OUTDIR/local_time_oidc_restart.json"
}
