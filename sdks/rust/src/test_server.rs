use std::{
    collections::BTreeMap,
    env,
    error::Error,
    fs::{self, File},
    io::{BufRead, BufReader, Read, Write},
    net::{SocketAddr, TcpStream},
    process::{Child, Command, ExitStatus, Stdio},
    thread,
    time::{Duration, Instant},
};

use serde::{Deserialize, Serialize};
use tempfile::TempDir;

// Deterministic local fixture credentials; never installed in production.
pub(crate) const TEST_TOKEN: &str = "lnt_m1_AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE";
pub(crate) const SECOND_TEST_TOKEN: &str = "lnt_m1_AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI";
const AUTHORITY_PROVISIONER_ENV: &str = "LANTERN_NATIVE_FIXTURE_AUTHORITY_PROVISIONER";

#[derive(Deserialize)]
struct NativeNode {
    public_origin: String,
}
#[derive(Deserialize)]
struct NativeFixture {
    nodes: Vec<NativeNode>,
    ca_file: String,
    client_cert_file: String,
    client_key_file: String,
}

// The production server binds port zero itself. Read its actual listener
// address without opening and releasing a competing reservation socket.
struct StartupLog(tempfile::NamedTempFile);

#[derive(Clone, Copy)]
enum StartupListener {
    Public,
    Metrics,
}

impl StartupListener {
    fn event(self) -> &'static str {
        match self {
            Self::Public => "lantern server starting",
            Self::Metrics => "metrics server starting",
        }
    }
}

impl StartupLog {
    fn bound_address(
        &self,
        listener: StartupListener,
    ) -> Result<Option<SocketAddr>, Box<dyn Error>> {
        // Startup metadata is small; never scan an unbounded child log.
        let reader = BufReader::new(self.0.reopen()?.take(64 * 1024));
        for line in reader.lines() {
            let line = line?;
            let Ok(event) = serde_json::from_str::<serde_json::Value>(&line) else {
                continue;
            };
            if event.get("msg").and_then(|value| value.as_str()) != Some(listener.event()) {
                continue;
            }
            let address: SocketAddr = event
                .get("addr")
                .and_then(|value| value.as_str())
                .ok_or("production Lantern listener address missing")?
                .parse()?;
            if address.port() == 0 {
                return Err("production Lantern listener port is still zero".into());
            }
            if matches!(listener, StartupListener::Metrics) && !address.ip().is_loopback() {
                return Err("production Lantern metrics listener is outside loopback".into());
            }
            return Ok(Some(address));
        }
        Ok(None)
    }
}

impl Drop for StartupLog {
    fn drop(&mut self) {
        // GoServer reaps its child first. Preserve all original stderr in the
        // test log, including failures before a bound address was published.
        let copied = self
            .0
            .reopen()
            .and_then(|mut file| std::io::copy(&mut file, &mut std::io::stderr()));
        if let Err(error) = copied {
            eprintln!("failed to retain real-wire Lantern stderr: {error}");
        }
    }
}

pub(crate) struct GoServer {
    child: Child,
    port: u16,
    native: Option<NativeFixture>,
    _files: TempDir,
    _startup_log: Option<StartupLog>,
    startup_deadline: Option<Instant>,
}

fn write_private_fixture(
    fixture: &std::ffi::OsStr,
    path: &std::path::Path,
    bytes: Vec<u8>,
) -> std::io::Result<()> {
    let mut child = Command::new(fixture)
        .arg("-private-input")
        .arg(path)
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn()?;
    let written = child
        .stdin
        .take()
        .ok_or_else(|| std::io::Error::other("private input pipe missing"))?
        .write_all(&bytes);
    let status = child.wait()?;
    written?;
    if !status.success() {
        return Err(std::io::Error::other(
            "native private input creation failed",
        ));
    }
    Ok(())
}

fn fixture_failure_category(path: &std::path::Path) -> &'static str {
    let mut bytes = Vec::new();
    if File::open(path)
        .and_then(|file| file.take(4096).read_to_end(&mut bytes))
        .is_err()
    {
        return "unknown";
    }
    let text = String::from_utf8_lossy(&bytes);
    for line in text.lines() {
        if let Some(category) = line.strip_prefix("authfixture_failure:") {
            return match category {
                "configuration" => "configuration",
                "generation" => "generation",
                "spawn" => "spawn",
                "readiness" => "readiness",
                "publication" => "publication",
                "exit" => "exit",
                "private_input" => "private_input",
                _ => "unknown",
            };
        }
    }
    "unknown"
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum ReadinessReason {
    CaRead,
    CaParse,
    ClientIdentity,
    ChildExit,
    Request,
    Timeout,
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum ReadinessProbe {
    None,
    TlsCertificate,
    Timeout,
    Dial,
    Transport,
    Http,
    Json,
    Health,
    Capabilities,
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum ReadinessServerLog {
    Unavailable,
    None,
    Initialization,
    BindAddressInUse,
    SourceInputMissing,
    AuthorityTime,
    ServerExit,
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum HealthObservation {
    NotProbed,
    TransportFailure,
    HttpFailure,
    DecodeFailure,
    Missing,
    Serving,
    NotServing,
    Unknown,
    ServiceUnknown,
    Unrecognized,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum CapabilityObservation {
    NotProbed,
    TransportFailure,
    HttpFailure,
    DecodeFailure,
    Missing,
    Ready,
    NotReady,
    Uncertified,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum ObservationStatus {
    NotObserved,
    FirstObserved,
    Observed,
    Unavailable,
    Truncated,
    Incomplete,
    Invalid,
    Stale,
    Exhausted,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum InternalReadinessReason {
    NotEvaluated,
    Ready,
    RestartWait,
    ClockFault,
    NativeRevisionUnavailable,
    StoreRevisionRefusal,
    Context,
    Unavailable,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum WorkerObservation {
    NeverStarted,
    InProgress,
    Completed,
    Published,
    StoppedCanceled,
    Stopped,
}
#[derive(Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
enum HealthBranch {
    NotObserved,
    StaticRejection,
    RuntimeRejection,
    Serving,
    Error,
}
#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct InternalReadinessObservation {
    version: u8,
    sequence: u64,
    worker_started: u64,
    worker_done: u64,
    worker_publish: u64,
    worker_state: WorkerObservation,
    worker_reason: InternalReadinessReason,
    worker_age_ms: u64,
    health_count: u64,
    health_branch: HealthBranch,
    health_reason: InternalReadinessReason,
    exhausted: bool,
}
#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct PassiveReadinessObservation {
    status: ObservationStatus,
    age_ms: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    state: Option<InternalReadinessObservation>,
}
impl PassiveReadinessObservation {
    fn valid(&self) -> bool {
        match (&self.status, &self.state) {
            (
                ObservationStatus::FirstObserved
                | ObservationStatus::Observed
                | ObservationStatus::Stale
                | ObservationStatus::Exhausted,
                Some(s),
            ) => {
                s.version == 1
                    && (1..=64).contains(&s.sequence)
                    && s.worker_publish <= s.worker_done
                    && s.worker_done <= s.worker_started
            }
            (
                ObservationStatus::NotObserved
                | ObservationStatus::Unavailable
                | ObservationStatus::Truncated
                | ObservationStatus::Incomplete
                | ObservationStatus::Invalid,
                None,
            ) => true,
            _ => false,
        }
    }
}

mod startup;
use startup::StartupObservation;

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct ReadinessDiagnostic {
    reason: ReadinessReason,
    node: u8,
    port: u16,
    elapsed_ms: u64,
    probe: ReadinessProbe,
    http_status: u16,
    child_exited: bool,
    child_exit_code: i64,
    server_log: ReadinessServerLog,
    last_health: HealthObservation,
    last_capability: CapabilityObservation,
    health_probes: u32,
    capability_probes: u32,
    observation: PassiveReadinessObservation,
    #[serde(skip_serializing_if = "Option::is_none")]
    startup: Option<StartupObservation>,
}

fn native_startup_failure(path: &std::path::Path) -> String {
    let mut message = format!(
        "native fixture failed certified readiness: {}",
        fixture_failure_category(path)
    );
    // Retain only a bounded, typed record before GoServer drops its TempDir.
    // Never copy arbitrary private errors, response bodies or child log text.
    if let Ok(file) = File::open(path) {
        for line in BufReader::new(file.take(4096))
            .lines()
            .map_while(Result::ok)
        {
            if let Some(raw) = line.strip_prefix("authfixture_readiness:") {
                if let Ok(diagnostic) = serde_json::from_str::<ReadinessDiagnostic>(raw)
                    && diagnostic.node < 8
                    && diagnostic.http_status <= 599
                    && diagnostic.observation.valid()
                    && diagnostic
                        .startup
                        .as_ref()
                        .is_none_or(StartupObservation::valid)
                    && let Ok(safe) = serde_json::to_string(&diagnostic)
                {
                    message.push(' ');
                    message.push_str(&safe);
                }
                break;
            }
        }
    }
    message
}

impl GoServer {
    pub(crate) fn start(overrides: &[(&str, &str)]) -> Result<Self, Box<dyn Error>> {
        Self::start_public(overrides, "")
    }

    pub(crate) fn start_with_metrics() -> Result<(Self, SocketAddr), Box<dyn Error>> {
        let mut server = Self::start_public(&[], "127.0.0.1:0")?;
        let metrics = server.wait_for_bound_address(StartupListener::Metrics)?;
        Ok((server, metrics))
    }

    fn start_public(
        overrides: &[(&str, &str)],
        metrics_addr: &str,
    ) -> Result<Self, Box<dyn Error>> {
        let binary = env::var_os("LANTERN_RUST_TEST_SERVER")
            .filter(|value| !value.is_empty())
            .ok_or("set LANTERN_RUST_TEST_SERVER to the built production Go server")?;
        if overrides.iter().any(|(name, _)| {
            matches!(
                *name,
                "LANTERN_DATA_DIR"
                    | "LANTERN_PORT"
                    | "LANTERN_METRICS_ADDR"
                    | "LANTERN_LOG_LEVEL"
                    | "LANTERN_LOG_FORMAT"
            )
        }) {
            return Err(
                "fixture owns the data directory, listener addresses, and startup logging".into(),
            );
        }
        let data_dir = tempfile::tempdir()?;
        let startup_log = StartupLog(tempfile::NamedTempFile::new()?);
        let deadline = Instant::now() + Duration::from_secs(15);
        let mut command = Command::new(binary);
        command
            .env("LANTERN_DATA_DIR", data_dir.path())
            .env("LANTERN_PORT", "0")
            .env("LANTERN_LOG_LEVEL", "info")
            .env("LANTERN_LOG_FORMAT", "json")
            .env("LANTERN_METRICS_ADDR", metrics_addr)
            .env_remove("LANTERN_AUTH_TOKENS")
            .env("LANTERN_TLS_CERT_FILE", "")
            .env("LANTERN_TLS_KEY_FILE", "")
            .env("LANTERN_TLS_CLIENT_CA_FILE", "")
            .env_remove("LANTERN_RUST_TEST_SERVER")
            .env_remove("LANTERN_RUST_TEST_AUTH_FIXTURE")
            .env_remove(AUTHORITY_PROVISIONER_ENV)
            .stdin(Stdio::null())
            .stdout(Stdio::inherit())
            .stderr(Stdio::from(startup_log.0.reopen()?));
        for (name, value) in overrides {
            command.env(name, value);
        }
        let mut result = Self {
            child: command.spawn()?,
            port: 0,
            native: None,
            _files: data_dir,
            _startup_log: Some(startup_log),
            startup_deadline: Some(deadline),
        };
        result.port = result
            .wait_for_bound_address(StartupListener::Public)?
            .port();
        Ok(result)
    }

    fn wait_for_bound_address(
        &mut self,
        listener: StartupListener,
    ) -> Result<SocketAddr, Box<dyn Error>> {
        let deadline = self.readiness_deadline();
        loop {
            if let Some(status) = self.child.try_wait()? {
                return Err(format!(
                    "production Lantern exited before listener readiness: {status}"
                )
                .into());
            }
            if let Some(address) = self
                ._startup_log
                .as_ref()
                .ok_or("production Lantern startup log missing")?
                .bound_address(listener)?
            {
                return Ok(address);
            }
            if Instant::now() >= deadline {
                return Err(format!(
                    "production Lantern bound address event did not arrive in 15 seconds: {}",
                    listener.event()
                )
                .into());
            }
            thread::sleep(Duration::from_millis(25));
        }
    }

    pub(crate) fn readiness_deadline(&self) -> Instant {
        self.startup_deadline
            .unwrap_or_else(|| Instant::now() + Duration::from_secs(15))
    }

    pub(crate) fn start_authenticated(
        overrides: &[(&str, &str)],
        mtls: bool,
        receipts: bool,
    ) -> Result<Self, Box<dyn Error>> {
        Self::start_authenticated_cohort(1, overrides, mtls, receipts)
    }
    pub(crate) fn start_authenticated_cohort(
        count: usize,
        overrides: &[(&str, &str)],
        mtls: bool,
        receipts: bool,
    ) -> Result<Self, Box<dyn Error>> {
        if !(1..=8).contains(&count) {
            return Err("invalid native fixture cohort".into());
        }
        let server =
            env::var_os("LANTERN_RUST_TEST_SERVER").ok_or("production Server binary required")?;
        let fixture = env::var_os("LANTERN_RUST_TEST_AUTH_FIXTURE")
            .ok_or("native authfixture binary required")?;
        let provisioner = env::var_os(AUTHORITY_PROVISIONER_ENV)
            .ok_or("prebuilt same-source native authority provisioner required")?;
        let files = tempfile::tempdir()?;
        let credentials = files.path().join("credentials.json");
        write_private_fixture(
            &fixture,
            &credentials,
            serde_json::to_vec(&[TEST_TOKEN, SECOND_TEST_TOKEN])?,
        )?;
        let override_file = files.path().join("overrides.json");
        let configured: BTreeMap<&str, &str> = overrides.iter().copied().collect();
        write_private_fixture(
            &fixture,
            &override_file,
            serde_json::to_vec(&vec![configured; count])?,
        )?;
        let diagnostic_path = files.path().join("fixture-startup.log");
        write_private_fixture(&fixture, &diagnostic_path, vec![b'\n'])?;
        let diagnostics = fs::OpenOptions::new().append(true).open(&diagnostic_path)?;
        let mut command = Command::new(fixture);
        command
            .args(["-directory"])
            .arg(files.path().join("trust"))
            .arg("-allocated-nodes")
            .arg(count.to_string())
            .arg("-tokens-file")
            .arg(&credentials)
            .arg("-overrides-file")
            .arg(&override_file)
            .arg("-serve")
            .arg(server)
            .arg("-authority-provisioner")
            .arg(provisioner)
            .env_remove(AUTHORITY_PROVISIONER_ENV)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::from(diagnostics));
        if mtls {
            command.arg("-public-mtls");
        }
        if receipts {
            command.arg("-receipt");
        }
        let child = command.spawn()?;
        let mut result = Self {
            child,
            port: 0,
            native: None,
            _files: files,
            _startup_log: None,
            startup_deadline: None,
        };
        // A failed readiness/JSON read still owns the supervisor for cleanup.
        let mut line = String::new();
        let stdout = result
            .child
            .stdout
            .take()
            .ok_or("fixture metadata pipe missing")?;
        BufReader::new(stdout).read_line(&mut line)?;
        if line.is_empty() {
            return Err(native_startup_failure(&diagnostic_path).into());
        }
        let native: NativeFixture = serde_json::from_str(&line)?;
        if native.nodes.len() != count {
            return Err("native fixture node count drift".into());
        }
        result.port = native.nodes[0]
            .public_origin
            .rsplit_once(':')
            .ok_or("invalid native public origin")?
            .1
            .parse()?;
        result.native = Some(native);
        Ok(result)
    }
    pub(crate) fn endpoint(&self, node: usize) -> Result<&str, Box<dyn Error>> {
        Ok(&self
            .native
            .as_ref()
            .ok_or("native fixture required")?
            .nodes
            .get(node)
            .ok_or("invalid fixture node")?
            .public_origin)
    }
    pub(crate) fn ca_pem(&self) -> Result<Vec<u8>, Box<dyn Error>> {
        Ok(fs::read(
            &self
                .native
                .as_ref()
                .ok_or("native fixture required")?
                .ca_file,
        )?)
    }
    pub(crate) fn client_identity(&self) -> Result<(Vec<u8>, Vec<u8>), Box<dyn Error>> {
        let native = self.native.as_ref().ok_or("native fixture required")?;
        Ok((
            fs::read(&native.client_cert_file)?,
            fs::read(&native.client_key_file)?,
        ))
    }
    pub(crate) fn port(&self) -> u16 {
        self.port
    }

    pub(crate) fn try_wait(&mut self) -> Result<Option<ExitStatus>, Box<dyn Error>> {
        Ok(self.child.try_wait()?)
    }

    pub(crate) fn wait_for_listener(&mut self) -> Result<(), Box<dyn Error>> {
        let addr = SocketAddr::from(([127, 0, 0, 1], self.port));
        let deadline = self.readiness_deadline();
        loop {
            if let Some(status) = self.child.try_wait()? {
                return Err(format!(
                    "production Lantern exited before listener readiness: {status}"
                )
                .into());
            }
            if TcpStream::connect_timeout(&addr, Duration::from_millis(200)).is_ok() {
                return Ok(());
            }
            if Instant::now() >= deadline {
                return Err("production Lantern listener did not start in 15 seconds".into());
            }
            thread::sleep(Duration::from_millis(25));
        }
    }
}

impl Drop for GoServer {
    fn drop(&mut self) {
        // Only the native supervisor has a shutdown pipe. Let it reap the
        // cohort even when startup failed before it returned node metadata.
        if let Some(mut input) = self.child.stdin.take() {
            let _ = input.write_all(b"shutdown\n");
            drop(input);
            let deadline = Instant::now() + Duration::from_secs(15);
            while Instant::now() < deadline {
                if matches!(self.child.try_wait(), Ok(Some(_))) {
                    return;
                }
                thread::sleep(Duration::from_millis(25));
            }
        }
        match self.child.try_wait() {
            Ok(Some(_)) => return,
            Ok(None) => {
                if let Err(error) = self.child.kill() {
                    eprintln!("failed to stop real-wire Lantern server: {error}");
                }
            }
            Err(error) => eprintln!("failed to inspect real-wire Lantern server: {error}"),
        }
        if let Err(error) = self.child.wait() {
            eprintln!("failed to reap real-wire Lantern server: {error}");
        }
    }
}

#[cfg(test)]
mod diagnostic_tests {
    use super::*;

    #[test]
    fn readiness_detail_survives_cleanup_without_private_text() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("diagnostic");
        let mut record = serde_json::json!({
            "reason": "child_exit", "node": 0, "port": 12345,
            "elapsed_ms": 37, "probe": "dial", "http_status": 0,
            "child_exited": true, "child_exit_code": 23,
            "server_log": "bind_address_in_use",
            "last_health": "not_serving", "last_capability": "not_probed",
            "health_probes": 1, "capability_probes": 0,
            "observation": {"status":"first_observed", "age_ms":0, "state": {
                "version":1, "sequence":1, "worker_started":1, "worker_done":1,
                "worker_publish":1, "worker_state":"published", "worker_reason":"clock_fault",
                "worker_age_ms":5, "health_count":1, "health_branch":"static_rejection",
                "health_reason":"not_evaluated", "exhausted":false
            }}
        });
        record["startup"] = startup::fixture_record();
        fs::write(&path, format!("private-token-key-body\nauthfixture_failure:readiness\nauthfixture_readiness:{record}\n")).unwrap();
        let retained = native_startup_failure(&path);
        for category in ["source_input_missing", "authority_time"] {
            let mut adoption = record.clone();
            adoption["server_log"] = serde_json::json!(category);
            fs::write(&path, format!("private-token-key-body\nauthfixture_failure:spawn\nauthfixture_readiness:{adoption}\n")).unwrap();
            let retained = native_startup_failure(&path);
            assert!(retained.contains("native fixture failed certified readiness: spawn"));
            assert!(retained.contains(category));
            assert!(!retained.contains("private-token-key-body"));
        }
        drop(dir);
        assert!(!path.exists());
        assert!(retained.contains(r#""reason":"child_exit""#));
        assert!(retained.contains(r#""child_exit_code":23"#));
        assert!(retained.contains(r#""port":12345"#));
        assert!(retained.contains(r#""elapsed_ms":37"#));
        assert!(retained.contains(r#""last_capability":"not_probed""#));
        assert!(retained.contains(r#""worker_reason":"clock_fault""#));
        assert!(retained.contains(r#""health_reason":"not_evaluated""#));
        assert!(retained.contains(r#""first_read_error":"aborted""#));
        assert!(retained.contains(r#""final_read_error":"timeout""#));
        assert!(retained.contains(r#""read_count":2"#));
        assert!(retained.len() < 4096);
        assert!(!retained.contains("private-token-key-body"));

        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("diagnostic");
        for (field, value) in [
            ("reason", serde_json::json!("private-token-key-body")),
            ("probe", serde_json::json!("private-token-key-body")),
            ("server_log", serde_json::json!("private-token-key-body")),
            ("body", serde_json::json!("private-token-key-body")),
            ("node", serde_json::json!(8)),
            ("port", serde_json::json!(65536)),
            ("elapsed_ms", serde_json::json!(-1)),
            ("http_status", serde_json::json!(600)),
            ("last_health", serde_json::json!("private-token-key-body")),
            (
                "last_capability",
                serde_json::json!("private-token-key-body"),
            ),
            ("health_probes", serde_json::json!(-1)),
        ] {
            let mut invalid = record.clone();
            invalid[field] = value;
            fs::write(
                &path,
                format!("authfixture_failure:readiness\nauthfixture_readiness:{invalid}\n"),
            )
            .unwrap();
            assert_eq!(
                native_startup_failure(&path),
                "native fixture failed certified readiness: readiness"
            );
        }
        for (field, value) in [
            ("version", serde_json::json!(2)),
            ("sequence", serde_json::json!(65)),
            ("worker_publish", serde_json::json!(2)),
            ("worker_reason", serde_json::json!("private-token-key-body")),
            ("health_reason", serde_json::json!("private-token-key-body")),
            ("worker_age_ms", serde_json::json!(-1)),
            ("body", serde_json::json!("private-token-key-body")),
        ] {
            let mut invalid = record.clone();
            invalid["observation"]["state"][field] = value;
            fs::write(
                &path,
                format!("authfixture_failure:readiness\nauthfixture_readiness:{invalid}\n"),
            )
            .unwrap();
            assert_eq!(
                native_startup_failure(&path),
                "native fixture failed certified readiness: readiness"
            );
        }
        fs::write(
            &path,
            format!("{}\nauthfixture_readiness:{record}\n", "x".repeat(4096)),
        )
        .unwrap();
        assert_eq!(
            native_startup_failure(&path),
            "native fixture failed certified readiness: unknown"
        );
    }

    #[test]
    fn only_fixed_fixture_categories_leave_private_logs() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("diagnostic");
        for (content, expected) in [
            ("authfixture_failure:readiness\n", "readiness"),
            ("authfixture_failure:private credential\n", "unknown"),
            ("raw private key content\n", "unknown"),
            (
                "authfixture_failure:exit extra private content\n",
                "unknown",
            ),
        ] {
            fs::write(&path, content).unwrap();
            assert_eq!(fixture_failure_category(&path), expected);
        }
        fs::write(&path, vec![b'x'; 8192]).unwrap();
        assert_eq!(fixture_failure_category(&path), "unknown");
    }

    #[test]
    fn startup_port_comes_only_from_the_bound_listener() -> Result<(), Box<dyn Error>> {
        let log = StartupLog(tempfile::NamedTempFile::new()?);
        fs::write(
            log.0.path(),
            concat!(
                "{\"msg\":\"lantern starting\",\"port\":0}\n",
                "{\"msg\":\"metrics server starting\",\"addr\":\"127.0.0.1:9090\"}\n",
                "{\"msg\":\"lantern server starting\",\"addr\":\"[::]:45678\"}\n"
            ),
        )?;
        assert_eq!(
            log.bound_address(StartupListener::Public)?,
            Some("[::]:45678".parse()?)
        );
        assert_eq!(
            log.bound_address(StartupListener::Metrics)?,
            Some("127.0.0.1:9090".parse()?)
        );
        for event in [
            r#"{"msg":"lantern server starting"}"#,
            r#"{"msg":"lantern server starting","addr":"[::]:0"}"#,
            r#"{"msg":"lantern server starting","addr":"not a socket"}"#,
        ] {
            fs::write(log.0.path(), event)?;
            assert!(log.bound_address(StartupListener::Public).is_err());
        }
        for event in [
            r#"{"msg":"metrics server starting","addr":"127.0.0.1:0"}"#,
            r#"{"msg":"metrics server starting","addr":"0.0.0.0:43210"}"#,
        ] {
            fs::write(log.0.path(), event)?;
            assert!(log.bound_address(StartupListener::Metrics).is_err());
            assert_eq!(log.bound_address(StartupListener::Public)?, None);
        }
        fs::write(
            log.0.path(),
            r#"{"msg":"lantern server starting","addr":"127.0.0.1:45679"}"#,
        )?;
        assert_eq!(
            log.bound_address(StartupListener::Public)?,
            Some("127.0.0.1:45679".parse()?)
        );
        assert_eq!(log.bound_address(StartupListener::Metrics)?, None);
        fs::write(
            log.0.path(),
            r#"{"msg":"lantern server starting","addr":"[::]:"#,
        )?;
        assert_eq!(log.bound_address(StartupListener::Public)?, None);
        let mut oversized = vec![b'x'; 64 * 1024];
        oversized.extend_from_slice(
            b"\n{\"msg\":\"lantern server starting\",\"addr\":\"[::]:45678\"}\n",
        );
        fs::write(log.0.path(), oversized)?;
        assert_eq!(log.bound_address(StartupListener::Public)?, None);
        // Keep the synthetic diagnostic fixture quiet when its log is replayed.
        fs::write(log.0.path(), "")?;
        Ok(())
    }

    #[tokio::test]
    #[ignore = "set LANTERN_RUST_TEST_SERVER to the production Go server binary"]
    async fn real_wire_fixture_owns_ephemeral_listener_on_return() -> Result<(), Box<dyn Error>> {
        async fn require_serving(server: &GoServer) -> Result<(), Box<dyn Error>> {
            use tonic_health::pb::{
                HealthCheckRequest, health_check_response::ServingStatus,
                health_client::HealthClient,
            };
            let check = async {
                let channel = tonic::transport::Endpoint::from_shared(format!(
                    "http://127.0.0.1:{}",
                    server.port()
                ))?
                .connect_timeout(Duration::from_secs(1))
                .connect()
                .await?;
                let mut request = tonic::Request::new(HealthCheckRequest {
                    service: "graph.v1.LanternService".into(),
                });
                request.set_timeout(Duration::from_secs(1));
                let response = HealthClient::new(channel).check(request).await?;
                assert_eq!(response.get_ref().status, ServingStatus::Serving as i32);
                Ok::<(), Box<dyn Error>>(())
            };
            tokio::time::timeout_at(
                tokio::time::Instant::from_std(server.readiness_deadline()),
                check,
            )
            .await?
        }

        let (mut first, metrics) = GoServer::start_with_metrics()?;
        let mut second = GoServer::start(&[])?;
        assert_ne!(first.port(), 0);
        assert_ne!(first.port(), second.port());
        assert_ne!(metrics.port(), first.port());
        assert_ne!(metrics.port(), second.port());
        for server in [&mut first, &mut second] {
            assert!(server.try_wait()?.is_none());
            let log = server._startup_log.as_ref().ok_or("startup log missing")?;
            let address = log
                .bound_address(StartupListener::Public)?
                .ok_or("bound address missing")?;
            assert_eq!(address.port(), server.port());
            let events = BufReader::new(log.0.reopen()?.take(64 * 1024)).lines();
            let mut requested_ephemeral_port = false;
            for line in events {
                let Ok(event) = serde_json::from_str::<serde_json::Value>(&line?) else {
                    continue;
                };
                if event["msg"] == "lantern starting" && event["port"] == 0 {
                    requested_ephemeral_port = true;
                }
            }
            assert!(requested_ephemeral_port, "the child must request port zero");
            // Bound-port discovery and wire readiness share the original budget.
            let deadline = server.readiness_deadline();
            server.wait_for_listener()?;
            require_serving(server).await?;
            assert_eq!(server.readiness_deadline(), deadline);
        }

        // Rebinding a live address need not fail on Windows. Prove ownership
        // through the existing connection closing when its child is reaped,
        // while the other live child's actual Health endpoint keeps serving.
        let deadline = first.readiness_deadline();
        deadline
            .checked_duration_since(Instant::now())
            .ok_or("first fixture startup deadline expired")?;
        let timeout = tokio::time::Instant::from_std(deadline);
        let mut connection = tokio::time::timeout_at(
            timeout,
            tokio::net::TcpStream::connect(SocketAddr::from(([127, 0, 0, 1], first.port()))),
        )
        .await
        .map_err(|error| format!("ownership connection exceeded startup deadline: {error}"))?
        .map_err(|error| format!("ownership connection failed: {error}"))?;
        drop(first);
        deadline
            .checked_duration_since(Instant::now())
            .ok_or("first fixture startup deadline expired during cleanup")?;
        // A reset socket may reject setsockopt on macOS. Use the original
        // absolute deadline without configuring a socket after child exit.
        let closed = tokio::time::timeout_at(
            timeout,
            tokio::io::AsyncReadExt::read(&mut connection, &mut [0]),
        )
        .await
        .map_err(|error| format!("owned child close exceeded startup deadline: {error}"))?;
        deadline
            .checked_duration_since(Instant::now())
            .ok_or("first fixture startup deadline expired during close observation")?;
        match closed {
            Ok(0) => {}
            Err(error)
                if matches!(
                    error.kind(),
                    std::io::ErrorKind::ConnectionReset | std::io::ErrorKind::ConnectionAborted
                ) => {}
            result => {
                return Err(format!("owned child connection did not close: {result:?}").into());
            }
        }
        assert!(second.try_wait()?.is_none());
        require_serving(&second).await?;
        Ok(())
    }
}
