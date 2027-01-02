//! Starts the pinned engine a profile asks for and speaks OpenAI chat completions to it.
//! NInfer-all, llama-server and UnbiasedStrata share one wire format; only the launch arguments differ.
use crate::config::{Config, EngineKind, Paths, Profile, Sampling, expand, write_private};
use anyhow::{Context, Result, anyhow, bail};
use futures_util::StreamExt;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::VecDeque;
use std::path::PathBuf;
use std::process::Stdio;
use std::sync::{Arc, Mutex as StdMutex};
use std::time::{Duration, Instant};
use tokio::io::{AsyncBufReadExt, AsyncRead, BufReader};
use tokio::process::{Child, Command};
use tokio::sync::Mutex;
use tokio_util::sync::CancellationToken;

const START_TIMEOUT: Duration = Duration::from_secs(900);

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(tag = "state", rename_all = "lowercase")]
pub enum State {
    Stopped,
    Starting { profile: String },
    Ready { profile: String },
    Failed { error: String },
}

#[derive(Clone)]
pub struct Client {
    http: reqwest::Client,
    base: String,
    key: String,
    pub model: String,
}

#[derive(Clone, Debug, Default, PartialEq)]
pub struct ToolCall {
    pub id: String,
    pub name: String,
    pub args: String,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
pub struct Timings {
    #[serde(default)]
    pub prompt_n: u64,
    #[serde(default)]
    pub prompt_ms: f64,
    #[serde(default)]
    pub prompt_per_second: f64,
    #[serde(default)]
    pub predicted_n: u64,
    #[serde(default)]
    pub predicted_ms: f64,
    #[serde(default)]
    pub predicted_per_second: f64,
    #[serde(default)]
    pub draft_n: u64,
    #[serde(default)]
    pub draft_n_accepted: u64,
}

impl Timings {
    pub fn decode_tps(&self) -> Option<f64> {
        if self.predicted_per_second.is_finite() && self.predicted_per_second > 0.0 {
            Some(self.predicted_per_second)
        } else if self.predicted_n > 0 && self.predicted_ms > 0.0 {
            Some(self.predicted_n as f64 / (self.predicted_ms / 1000.0))
        } else {
            None
        }
    }

    pub fn draft_pct(&self) -> Option<f64> {
        (self.draft_n > 0)
            .then(|| (self.draft_n_accepted as f64 / self.draft_n as f64 * 100.0).clamp(0.0, 100.0))
    }

    fn merge_json(&mut self, obj: &Value) {
        if let Some(v) = obj["prompt_n"].as_u64() {
            self.prompt_n = v;
        }
        if let Some(v) = obj["prompt_ms"].as_f64() {
            self.prompt_ms = v;
        }
        if let Some(v) = obj["prompt_per_second"].as_f64() {
            self.prompt_per_second = v;
        }
        if let Some(v) = obj["predicted_n"].as_u64() {
            self.predicted_n = v;
        }
        if let Some(v) = obj["predicted_ms"].as_f64() {
            self.predicted_ms = v;
        }
        if let Some(v) = obj["predicted_per_second"].as_f64() {
            self.predicted_per_second = v;
        }
        if let Some(v) = obj["draft_n"].as_u64() {
            self.draft_n = v;
        }
        if let Some(v) = obj["draft_n_accepted"].as_u64() {
            self.draft_n_accepted = v;
        }
    }
}

#[derive(Debug)]
pub enum Delta {
    Text(String),
    Reasoning(String),
    Progress {
        done: u64,
        total: u64,
    },
    /// Live generation speed and speculative decoding draft counts from engine `timings`.
    Metrics {
        tokens: u64,
        tps: f64,
        draft_n: u64,
        draft_accepted: u64,
    },
    /// A tool call's name is known; its arguments are still streaming.
    Tool(String),
}

#[derive(Clone, Debug, Default)]
pub struct Reply {
    pub text: String,
    pub reasoning: String,
    pub reasoning_secs: f32,
    pub tools: Vec<ToolCall>,
    pub prompt_tokens: u64,
    pub output_tokens: u64,
    pub prefill_secs: f64,
    pub secs: f64,
    pub finish: String,
    pub timings: Timings,
}

impl Reply {
    pub fn tps(&self) -> f64 {
        if let Some(tps) = self.timings.decode_tps() {
            return tps;
        }
        if self.output_tokens <= 1 {
            return self.output_tokens as f64 / self.secs.max(0.05);
        }
        self.output_tokens.saturating_sub(1) as f64 / (self.secs - self.prefill_secs).max(0.05)
    }

    fn apply(&mut self, chunk: &Value, on: &mut impl FnMut(Delta)) -> Result<()> {
        if let Some(error) = chunk.get("error") {
            bail!(
                "engine: {}",
                error["message"].as_str().unwrap_or(&error.to_string())
            );
        }
        if let Some(p) = chunk.get("prompt_progress").filter(|p| p.is_object()) {
            on(Delta::Progress {
                done: p["processed"].as_u64().unwrap_or(0),
                total: p["total"].as_u64().unwrap_or(0),
            });
        }
        if let Some(t) = chunk.get("timings").filter(|t| t.is_object()) {
            self.timings.merge_json(t);
            let tps = self.timings.decode_tps().unwrap_or(0.0);
            if self.timings.predicted_n > 0 || tps > 0.0 || self.timings.draft_n > 0 {
                on(Delta::Metrics {
                    tokens: self.timings.predicted_n,
                    tps,
                    draft_n: self.timings.draft_n,
                    draft_accepted: self.timings.draft_n_accepted,
                });
            }
        }
        if let Some(u) = chunk.get("usage").filter(|u| u.is_object()) {
            self.prompt_tokens = u["prompt_tokens"].as_u64().unwrap_or(self.prompt_tokens);
            self.output_tokens = u["completion_tokens"]
                .as_u64()
                .unwrap_or(self.output_tokens);
        }
        let choice = &chunk["choices"][0];
        if let Some(reason) = choice["finish_reason"].as_str() {
            self.finish = reason.into();
        }
        let delta = &choice["delta"];
        if let Some(t) = delta["reasoning_content"]
            .as_str()
            .or(delta["reasoning"].as_str())
            .filter(|t| !t.is_empty())
        {
            self.reasoning.push_str(t);
            on(Delta::Reasoning(t.into()));
        }
        if let Some(t) = delta["content"].as_str().filter(|t| !t.is_empty()) {
            self.text.push_str(t);
            on(Delta::Text(t.into()));
        }
        for call in delta["tool_calls"].as_array().into_iter().flatten() {
            let has_id = call["id"].as_str().is_some_and(|i| !i.is_empty());
            let index = call["index"]
                .as_u64()
                .map(|i| i as usize)
                .unwrap_or_else(|| {
                    if !has_id && !self.tools.is_empty() {
                        self.tools.len() - 1
                    } else {
                        self.tools.len()
                    }
                });
            if index > 63 {
                bail!("engine sent too many tool calls");
            }
            if self.tools.len() <= index {
                self.tools.resize(index + 1, ToolCall::default());
            }
            let slot = &mut self.tools[index];
            if let Some(id) = call["id"].as_str().filter(|i| !i.is_empty()) {
                slot.id = id.into();
            }
            if let Some(name) = call["function"]["name"].as_str().filter(|n| !n.is_empty()) {
                slot.name.push_str(name);
                on(Delta::Tool(slot.name.clone()));
            }
            slot.args
                .push_str(call["function"]["arguments"].as_str().unwrap_or(""));
        }
        Ok(())
    }
}

impl Client {
    fn post(&self, path: &str, body: &Value) -> reqwest::RequestBuilder {
        self.http
            .post(format!("{}{path}", self.base))
            .bearer_auth(&self.key)
            .json(body)
    }

    /// Stream one chat completion. Dropping the future closes the connection, which stops the engine.
    pub async fn chat(&self, mut body: Value, mut on: impl FnMut(Delta)) -> Result<Reply> {
        body["model"] = json!(self.model);
        body["stream"] = json!(true);
        body["stream_options"] = json!({"include_usage": true});
        body["return_progress"] = json!(true);
        body["timings_per_token"] = json!(true);
        let start = Instant::now();
        let response = self
            .post("/v1/chat/completions", &body)
            .send()
            .await
            .context("the engine is not answering")?;
        if !response.status().is_success() {
            let status = response.status();
            let text = response.text().await.unwrap_or_default();
            let message = serde_json::from_str::<Value>(&text)
                .ok()
                .and_then(|v| v["error"]["message"].as_str().map(str::to_string));
            bail!(
                "engine: {status}: {}",
                message.unwrap_or_else(|| text.chars().take(300).collect())
            );
        }
        let mut reply = Reply::default();
        let mut first: Option<Instant> = None;
        let mut thinking: Option<Instant> = None;
        let mut buffer: Vec<u8> = Vec::new();
        let mut stream = response.bytes_stream();
        let mut finished = false;
        'read: while let Some(bytes) = stream.next().await {
            buffer.extend_from_slice(&bytes.context("the engine closed the stream")?);
            let mut used = 0;
            while let Some(end) = buffer[used..].iter().position(|b| *b == b'\n') {
                let line = String::from_utf8_lossy(&buffer[used..used + end])
                    .trim()
                    .to_string();
                used += end + 1;
                let Some(data) = line.strip_prefix("data:").map(str::trim) else {
                    continue;
                };
                if data == "[DONE]" {
                    finished = true;
                    break 'read;
                }
                let before = (reply.reasoning.len(), reply.text.len() + reply.tools.len());
                reply.apply(
                    &serde_json::from_str(data).context("the engine sent bad JSON")?,
                    &mut on,
                )?;
                let after = (reply.reasoning.len(), reply.text.len() + reply.tools.len());
                if before != after {
                    first.get_or_insert_with(Instant::now);
                }
                if after.0 > before.0 {
                    thinking.get_or_insert_with(Instant::now);
                } else if after.1 > before.1
                    && let Some(t) = thinking.take()
                {
                    reply.reasoning_secs += t.elapsed().as_secs_f32();
                }
            }
            buffer.drain(..used);
        }
        if !finished && !buffer.is_empty() {
            let line = String::from_utf8_lossy(&buffer).trim().to_string();
            if let Some(data) = line.strip_prefix("data:").map(str::trim) {
                if data == "[DONE]" {
                    finished = true;
                } else if !data.is_empty() {
                    reply.apply(
                        &serde_json::from_str(data).context("the engine sent bad JSON")?,
                        &mut on,
                    )?;
                }
            }
        }
        if !finished && reply.finish.is_empty() {
            bail!("the engine stopped in the middle of a reply");
        }
        if let Some(t) = thinking {
            reply.reasoning_secs += t.elapsed().as_secs_f32();
        }
        reply.secs = start.elapsed().as_secs_f64();
        reply.prefill_secs = first.map_or(reply.secs, |f| (f - start).as_secs_f64());
        reply.tools.retain(|t| !t.name.is_empty());
        for (i, tool) in reply.tools.iter_mut().enumerate() {
            if tool.id.is_empty() {
                tool.id = format!("call_{}_{i}", crate::store::new_id());
            }
        }
        Ok(reply)
    }

    pub async fn count_tokens(&self, text: &str) -> Result<usize> {
        // Control spellings quoted in chat text are plain text to the engine, so count them that way.
        let body = json!({"content": text, "parse_special": false, "add_special": false});
        let v: Value = self
            .post("/tokenize", &body)
            .timeout(Duration::from_secs(20))
            .send()
            .await?
            .error_for_status()?
            .json()
            .await?;
        Ok(v["tokens"]
            .as_array()
            .context("no tokens in the reply")?
            .len())
    }
}

/// A process group that is killed when this is dropped. Basalt runs its engine as a child of a Python server,
/// and killing only the server would leave the model in GPU memory.
pub struct Group(Option<i32>);
impl Group {
    pub fn of(child: &Child) -> Self {
        Self(child.id().map(|id| id as i32))
    }
    pub fn forget(mut self) {
        self.0 = None;
    }
}
impl Drop for Group {
    fn drop(&mut self) {
        if let Some(id) = self.0 {
            unsafe { libc::killpg(id, libc::SIGKILL) };
        }
    }
}

#[derive(Default)]
struct EngineLog {
    stderr_head: Vec<String>,
    saw_usage: bool,
    stderr_tail: VecDeque<String>,
    stdout_tail: VecDeque<String>,
}

fn push_tail(q: &mut VecDeque<String>, line: String) {
    if q.len() == 12 {
        q.pop_front();
    }
    q.push_back(line);
}

fn record_line(log: &mut EngineLog, is_stderr: bool, line: String) {
    if is_stderr {
        if !log.saw_usage {
            let trimmed = line.trim();
            if trimmed.starts_with("usage:") || trimmed.starts_with("Usage:") {
                log.saw_usage = true;
            } else if !trimmed.is_empty() && log.stderr_head.len() < 16 {
                log.stderr_head.push(line.clone());
            }
        }
        push_tail(&mut log.stderr_tail, line);
    } else {
        push_tail(&mut log.stdout_tail, line);
    }
}

/// Prefer leading stderr error lines over a trailing `--help`/`NOTES` usage dump.
fn format_startup_log(log: &EngineLog) -> String {
    if !log.stderr_head.is_empty() {
        return log.stderr_head.join("\n");
    }
    let clean = |q: &VecDeque<String>| -> Vec<String> {
        let mut out = Vec::new();
        for l in q {
            let t = l.trim();
            if t.starts_with("usage:") || t.starts_with("Usage:") || t == "NOTES" {
                break;
            }
            if !t.is_empty() {
                out.push(l.clone());
            }
        }
        out
    };
    let err = clean(&log.stderr_tail);
    if !err.is_empty() {
        return err.join("\n");
    }
    let out = clean(&log.stdout_tail);
    if !out.is_empty() {
        return out.join("\n");
    }
    log.stderr_tail
        .iter()
        .chain(&log.stdout_tail)
        .cloned()
        .collect::<Vec<_>>()
        .join("\n")
}

struct Running {
    // Before the child, so the group goes first.
    _group: Group,
    profile_name: String,
    profile: Profile,
    child: Child,
    client: Client,
    tail: Arc<StdMutex<EngineLog>>,
}

pub struct Supervisor {
    paths: Paths,
    running: Mutex<Option<Running>>,
    state: StdMutex<State>,
    failures: StdMutex<(String, u32)>,
    /// Cancelled by `stop`, so it does not have to wait for a model that is still loading.
    stopping: StdMutex<CancellationToken>,
    notify: Box<dyn Fn(State) + Send + Sync>,
}

fn binary(configured: &str, dir: &str, name: &str) -> Result<PathBuf> {
    if !configured.is_empty() {
        let path = expand(configured);
        return path
            .exists()
            .then_some(path)
            .with_context(|| format!("{configured} does not exist"));
    }
    std::iter::once(PathBuf::from("/usr/lib/lostra/engines").join(dir))
        .chain(std::env::split_paths(
            &std::env::var_os("PATH").unwrap_or_default(),
        ))
        .map(|d| d.join(name))
        .find(|p| p.is_file())
        .with_context(|| format!("{name} is not installed (package lostra-{dir}) and not in PATH"))
}

pub fn engine_binary(cfg: &Config, kind: EngineKind) -> Result<PathBuf> {
    match kind {
        EngineKind::Ninfer => binary(&cfg.engines.ninfer, "ninfer", "ninfer-serve"),
        EngineKind::Llama => binary(&cfg.engines.llama, "llama", "llama-server"),
        EngineKind::Strata => binary(&cfg.engines.strata, "unbiased-strata", "unbiased-strata"),
        EngineKind::Basalt => binary(&cfg.engines.basalt, "basalt", "basalt"),
    }
}

/// What goes in the 0600 key file: NInfer reads a settings file, the others a bare key.
fn secret_text(kind: EngineKind, key: &str) -> String {
    if kind == EngineKind::Ninfer {
        format!("api-key = {key}\n")
    } else {
        format!("{key}\n")
    }
}

/// The part of a profile the running engine depends on. Sampling and prompts travel with each request instead.
fn launch_part(p: &Profile) -> Profile {
    Profile {
        sampling: Sampling {
            thinking: Default::default(),
            direct: Default::default(),
        },
        reasoning_effort: String::new(),
        image_budget_px: 0,
        system_prompt: None,
        system_prompt_file: None,
        download: vec![],
        measured: None,
        ..p.clone()
    }
}

/// Program arguments for a profile. `secret` is the path of the key file.
pub fn launch_args(
    cfg: &Config,
    p: &Profile,
    port: u16,
    key: &str,
    secret: &std::path::Path,
) -> Result<Vec<String>> {
    let model = cfg.find_model(&p.model)?.display().to_string();
    let mut args: Vec<String> = Vec::new();
    let mut add = |items: &[&str]| args.extend(items.iter().map(|s| s.to_string()));
    let (port, ctx) = (port.to_string(), p.ctx.to_string());
    match p.engine {
        EngineKind::Ninfer => {
            add(&[
                &model,
                "--config",
                &secret.display().to_string(),
                "--model-id",
                "lostra",
            ]);
            add(&[
                "--host",
                "127.0.0.1",
                "--port",
                &port,
                "--max-context",
                &ctx,
            ]);
            let has_table = p.ngram_table.as_ref().is_some_and(|s| !s.is_empty());
            if let Some(table) = p.ngram_table.as_ref().filter(|s| !s.is_empty()) {
                add(&[
                    "--ngram-table",
                    &cfg.find_model(table)?.display().to_string(),
                ]);
            }
            if let Some(res) = p.ngram_residency.as_ref().filter(|s| !s.is_empty()) {
                add(&["--ngram-residency", res]);
            } else if has_table {
                add(&["--ngram-residency", "disk"]);
            }
            for (flag, value) in [
                ("--expert-residency", &p.expert_residency),
                ("--kv-dtype", &p.kv_dtype),
                ("--spec", &p.spec),
            ] {
                if let Some(value) = value.as_ref().filter(|s| !s.is_empty()) {
                    add(&[flag, value]);
                }
            }
            if let Some(draft) = p.draft_model.as_ref().filter(|s| !s.is_empty()) {
                add(&[
                    "--draft-model",
                    &cfg.find_model(draft)?.display().to_string(),
                ]);
            }
            if let Some(n) = p.draft_tokens.filter(|_| {
                p.spec
                    .as_deref()
                    .is_some_and(|s| !s.is_empty() && s != "none")
            }) {
                add(&["--draft-tokens", &n.to_string()]);
            }
            if p.vision {
                add(&["--vision"]);
            }
            args.extend(p.extra_args.iter().cloned());
        }
        EngineKind::Llama => {
            add(&[
                "-m",
                &model,
                "--alias",
                "lostra",
                "--host",
                "127.0.0.1",
                "--port",
                &port,
                "-c",
                &ctx,
                "-np",
                "1",
                "--jinja",
            ]);
            add(&["--api-key-file", &secret.display().to_string()]);
            if let Some(mmproj) = p.mmproj.as_ref().filter(|s| p.vision && !s.is_empty()) {
                add(&["--mmproj", &cfg.find_model(mmproj)?.display().to_string()]);
            }
            if let Some(draft) = p.draft_model.as_ref().filter(|s| !s.is_empty()) {
                add(&["-md", &cfg.find_model(draft)?.display().to_string()]);
                if let Some(n) = p.draft_tokens {
                    // `--draft-max` was removed upstream; current llama-server wants this.
                    add(&["--spec-draft-n-max", &n.to_string()]);
                }
            }
            args.extend(p.extra_args.iter().cloned());
        }
        EngineKind::Strata => {
            // shortcut: the key is visible in /proc to other local users, because this engine reads no key file.
            add(&[
                "-m",
                &model,
                "--alias",
                "lostra",
                "--host",
                "127.0.0.1",
                "--port",
                &port,
                "--api-key",
                key,
            ]);
            if let Some(mmproj) = p.mmproj.as_ref().filter(|s| p.vision && !s.is_empty()) {
                add(&["--mmproj", &cfg.find_model(mmproj)?.display().to_string()]);
            }
            add(&["--", "--model", &model, "--max-context", &ctx]);
            args.extend(p.extra_args.iter().cloned());
        }
        EngineKind::Basalt => {
            add(&[
                "serve",
                "--model",
                &model,
                "--alias",
                "lostra",
                "--host",
                "127.0.0.1",
                "--port",
                &port,
                "--gpu",
                "0",
            ]);
            add(&[
                "--api-key-file",
                &secret.display().to_string(),
                "--max-context",
                &ctx,
            ]);
            // Lostra counts tokens itself, but a small difference should shorten the reply, not refuse it.
            add(&["--fit-max-tokens"]);
            if let Some(kv) = p.kv_dtype.as_ref().filter(|s| !s.is_empty()) {
                add(&["--kv", kv]);
            }
            if let Some(table) = p.ngram_residency.as_ref().filter(|s| !s.is_empty()) {
                add(&["--ple-io", if table == "disk" { "direct" } else { "ram" }]);
            }
            if p.vision {
                add(&["--vision", "dynamic"]);
            }
            args.extend(p.extra_args.iter().cloned());
        }
    }
    Ok(args)
}

impl Supervisor {
    pub fn new(paths: Paths, notify: impl Fn(State) + Send + Sync + 'static) -> Self {
        Self {
            paths,
            running: Mutex::new(None),
            state: StdMutex::new(State::Stopped),
            failures: StdMutex::new((String::new(), 0)),
            stopping: StdMutex::default(),
            notify: Box::new(notify),
        }
    }

    pub fn state(&self) -> State {
        self.state.lock().unwrap().clone()
    }

    fn set(&self, state: State) {
        *self.state.lock().unwrap() = state.clone();
        (self.notify)(state);
    }

    /// The running engine for a profile, started (or swapped in) if needed.
    pub async fn ensure(&self, cfg: &Config, name: &str, profile: &Profile) -> Result<Client> {
        let mut running = self.running.lock().await;
        let stopping = self.stopping.lock().unwrap().clone();
        if let Some(r) = running.as_mut() {
            if r.child.try_wait()?.is_none()
                && r.profile_name == name
                && launch_part(&r.profile) == launch_part(profile)
            {
                return Ok(r.client.clone());
            }
            shutdown(running.take()).await;
        }
        engine_binary(cfg, profile.engine)?;
        for file in crate::setup::needed(profile) {
            cfg.find_model(file)?;
        }
        if profile.engine == EngineKind::Ninfer {
            let model_path = cfg.find_model(&profile.model)?;
            let info = crate::model::inspect(&model_path);
            if info.is_table_only {
                bail!(
                    "{} is an N-gram/Engram table, not a model (set it under N-gram table instead)",
                    profile.model
                );
            }
            let has_table = profile.ngram_table.as_ref().is_some_and(|s| !s.is_empty())
                || profile
                    .extra_args
                    .iter()
                    .any(|a| a == "--no-ngram-table" || a == "--ngram-table");
            if info.needs_ngram && !has_table {
                bail!(
                    "{name} needs an external N-gram/Engram table. Pick one under N-gram table in Ctrl+P, or add --no-ngram-table to extra_args (degrades quality)."
                );
            }
        }
        self.set(State::Starting {
            profile: name.into(),
        });
        // Reset if this future is dropped half way, for example when the user cancels the turn.
        let mut guard = StartGuard {
            sup: self,
            done: false,
        };
        let failures = {
            let mut f = self.failures.lock().unwrap();
            if f.0 != name {
                *f = (name.into(), 0);
            }
            f.1
        };
        let start = async {
            if failures > 0 {
                tokio::time::sleep(Duration::from_secs(1 << failures.min(5))).await;
            }
            self.start(cfg, name, profile).await
        };
        let started = tokio::select! {
            r = start => r,
            _ = stopping.cancelled() => bail!("stopped"),
        };
        guard.done = true;
        match started {
            Ok(r) => {
                let client = r.client.clone();
                *running = Some(r);
                *self.failures.lock().unwrap() = (name.into(), 0);
                self.set(State::Ready {
                    profile: name.into(),
                });
                Ok(client)
            }
            Err(e) => {
                let mut f = self.failures.lock().unwrap();
                if f.0 == name {
                    f.1 += 1;
                } else {
                    *f = (name.into(), 1);
                }
                self.set(State::Failed {
                    error: format!("{e:#}"),
                });
                Err(e)
            }
        }
    }

    async fn start(&self, cfg: &Config, name: &str, profile: &Profile) -> Result<Running> {
        let bin = engine_binary(cfg, profile.engine)?;
        // shortcut: another process could take the port between this check and the engine's bind; it then fails to start and is retried.
        let port = std::net::TcpListener::bind("127.0.0.1:0")?
            .local_addr()?
            .port();
        let key = crate::vault::Key::random()
            .bytes()
            .iter()
            .map(|b| format!("{b:02x}"))
            .collect::<String>();
        let secret = self.paths.runtime.join("engine.key");
        let args = launch_args(cfg, profile, port, &key, &secret)?;
        write_private(&secret, secret_text(profile.engine, &key).as_bytes())?;
        let mut command = Command::new(&bin);
        command
            .args(&args)
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .kill_on_drop(true)
            .process_group(0);
        // Keep engine cache files on tmpfs: they can hold prompt text.
        command.current_dir(&self.paths.runtime);
        unsafe {
            command.pre_exec(|| {
                libc::prctl(libc::PR_SET_PDEATHSIG, libc::SIGTERM);
                Ok(())
            });
        }
        let mut child = command
            .spawn()
            .with_context(|| format!("start {}", bin.display()))?;
        let group = Group::of(&child);
        let tail = Arc::new(StdMutex::new(EngineLog::default()));
        keep_tail(child.stdout.take().context("no stdout")?, tail.clone(), false);
        keep_tail(child.stderr.take().context("no stderr")?, tail.clone(), true);
        let http = reqwest::Client::builder()
            .no_proxy()
            .connect_timeout(Duration::from_secs(5))
            .build()?;
        let client = Client {
            http: http.clone(),
            base: format!("http://127.0.0.1:{port}"),
            key,
            model: "lostra".into(),
        };
        let begun = Instant::now();
        loop {
            if let Some(status) = child.try_wait()? {
                tokio::time::sleep(Duration::from_millis(50)).await;
                let log = format_startup_log(&tail.lock().unwrap());
                bail!("{} stopped while loading ({status})\n{log}", bin.display());
            }
            let health = http
                .get(format!("{}/health", client.base))
                .timeout(Duration::from_secs(5))
                .send()
                .await;
            if let Ok(r) = health
                && r.status().is_success()
                // Basalt answers while it still loads, and says so.
                && r.json::<Value>().await.map_or(true, |v| v["loaded"] != json!(false))
            {
                break;
            }
            if begun.elapsed() > START_TIMEOUT {
                return Err(anyhow!(
                    "{} did not become ready in {} minutes",
                    bin.display(),
                    START_TIMEOUT.as_secs() / 60
                ));
            }
            tokio::time::sleep(Duration::from_millis(250)).await;
        }
        Ok(Running {
            _group: group,
            profile_name: name.into(),
            profile: profile.clone(),
            child,
            client,
            tail,
        })
    }

    /// If the engine died, record why. Returns true when it is gone.
    pub async fn check_dead(&self) -> bool {
        let mut running = self.running.lock().await;
        let Some(r) = running.as_mut() else {
            return true;
        };
        match r.child.try_wait() {
            Ok(Some(status)) => {
                let last = format_startup_log(&r.tail.lock().unwrap());
                let last = last.lines().last().unwrap_or("").to_string();
                *running = None;
                self.failures.lock().unwrap().1 += 1;
                self.set(State::Failed {
                    error: format!("engine stopped ({status}) {last}"),
                });
                true
            }
            _ => false,
        }
    }

    /// The client of an engine that is already up; never starts one.
    pub async fn current(&self) -> Option<Client> {
        self.running
            .try_lock()
            .ok()?
            .as_ref()
            .map(|r| r.client.clone())
    }

    pub async fn stop(&self) {
        std::mem::take(&mut *self.stopping.lock().unwrap()).cancel();
        let mut running = self.running.lock().await;
        shutdown(running.take()).await;
        let _ = std::fs::remove_file(self.paths.runtime.join("engine.key"));
        *self.failures.lock().unwrap() = (String::new(), 0);
        self.set(State::Stopped);
    }
}

fn keep_tail(
    out: impl AsyncRead + Unpin + Send + 'static,
    tail: Arc<StdMutex<EngineLog>>,
    is_stderr: bool,
) {
    tokio::spawn(async move {
        let mut reader = BufReader::new(out);
        let mut buf = Vec::new();
        loop {
            buf.clear();
            match reader.read_until(b'\n', &mut buf).await {
                Ok(0) | Err(_) => break,
                Ok(_) => {
                    let line = String::from_utf8_lossy(&buf);
                    let line = line
                        .trim_end_matches(['\r', '\n'])
                        .chars()
                        .take(400)
                        .collect();
                    record_line(&mut tail.lock().unwrap(), is_stderr, line);
                }
            }
        }
    });
}

struct StartGuard<'a> {
    sup: &'a Supervisor,
    done: bool,
}
impl Drop for StartGuard<'_> {
    fn drop(&mut self) {
        if !self.done {
            self.sup.set(State::Stopped);
        }
    }
}

async fn shutdown(running: Option<Running>) {
    let Some(mut r) = running else { return };
    if let Some(pid) = r.child.id() {
        // Nothing is lost by a hard stop; the engine only gets a moment to let go of the GPU in order.
        unsafe { libc::killpg(pid as i32, libc::SIGTERM) };
        if tokio::time::timeout(Duration::from_secs(5), r.child.wait())
            .await
            .is_err()
        {
            let _ = r.child.kill().await;
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::config::{Config, test_paths};

    #[test]
    fn reply_joins_streamed_pieces() {
        let mut r = Reply::default();
        let mut seen = 0;
        for chunk in [
            json!({"prompt_progress": {"total": 10, "processed": 5}, "choices": [{"delta": {}}]}),
            json!({"choices": [{"delta": {"reasoning_content": "hm"}}]}),
            json!({"choices": [{"delta": {"content": "Hi"}}]}),
            json!({"choices": [{"delta": {"tool_calls": [{"index": 1, "id": "b", "function": {"name": "y", "arguments": "{}"}}]}}]}),
            json!({"choices": [{"delta": {"tool_calls": [{"index": 0, "id": "a", "function": {"name": "x", "arguments": "{\"q\""}}]}}]}),
            json!({"choices": [{"delta": {"tool_calls": [{"index": 0, "function": {"arguments": ":1}"}}]}, "finish_reason": "tool_calls"}]}),
            json!({"choices": [{"delta": {}, "finish_reason": "stop"}], "timings": {"predicted_n": 3, "predicted_ms": 100.0, "predicted_per_second": 30.0, "draft_n": 8, "draft_n_accepted": 6}}),
            json!({"choices": [], "usage": {"prompt_tokens": 7, "completion_tokens": 3}}),
        ] {
            r.apply(&chunk, &mut |_| seen += 1).unwrap();
        }
        assert_eq!(
            (
                r.text.as_str(),
                r.reasoning.as_str(),
                r.prompt_tokens,
                r.output_tokens
            ),
            ("Hi", "hm", 7, 3)
        );
        assert_eq!(
            (r.tools[0].args.as_str(), r.tools[1].name.as_str(), seen),
            ("{\"q\":1}", "y", 6)
        );
        assert_eq!(
            (
                r.timings.draft_n,
                r.timings.draft_n_accepted,
                r.timings.draft_pct()
            ),
            (8, 6, Some(75.0))
        );
        assert_eq!(r.tps(), 30.0);
        assert!(
            r.apply(&json!({"error": {"message": "boom"}}), &mut |_| ())
                .is_err()
        );
    }

    #[test]
    fn tps_fallback_avoids_spikes_and_tool_continuation_without_index() {
        let mut r = Reply {
            output_tokens: 1,
            secs: 0.2,
            prefill_secs: 0.199,
            ..Default::default()
        };
        assert!(
            (r.tps() - 5.0).abs() < 0.01,
            "1-token reply must not spike to 1000 tok/s"
        );
        r.apply(&json!({"choices": [{"delta": {"tool_calls": [{"index": 0, "id": "c0", "function": {"name": "grep", "arguments": "{\"a\":"}}]}}]}), &mut |_| ()).unwrap();
        r.apply(
            &json!({"choices": [{"delta": {"tool_calls": [{"function": {"arguments": "1}"}}]}}]}),
            &mut |_| (),
        )
        .unwrap();
        assert_eq!(r.tools.len(), 1);
        assert_eq!(r.tools[0].args, "{\"a\":1}");
    }

    #[test]
    fn ninfer_arguments_follow_the_profile() {
        let dir = tempfile::tempdir().unwrap();
        let p = test_paths(dir.path());
        std::fs::create_dir_all(&p.config).unwrap();
        std::fs::write(
            p.config.join("config.toml"),
            format!("[models]\ndirs = [{:?}]\n", dir.path()),
        )
        .unwrap();
        let cfg = Config::load(&p).unwrap();
        let mut prof: Profile = Config::template(EngineKind::Ninfer).try_into().unwrap();
        prof.model = "model.ninfer".into();
        prof.ngram_table = Some("ngram-table.ninfer".into());
        prof.ngram_residency = Some("ram".into());
        prof.expert_residency = Some("host".into());
        prof.spec = Some("mtp".into());
        prof.draft_tokens = Some(6);
        prof.kv_dtype = Some("rk8v4".into());
        prof.vision = true;
        prof.ctx = 131_072;
        let secret = dir.path().join("k");
        assert!(
            launch_args(&cfg, &prof, 1, "K", &secret).is_err(),
            "missing model must be reported"
        );
        std::fs::write(dir.path().join(&prof.model), "").unwrap();
        std::fs::write(dir.path().join(prof.ngram_table.as_ref().unwrap()), "").unwrap();
        let args = launch_args(&cfg, &prof, 47811, "SECRET", &secret)
            .unwrap()
            .join(" ");
        for want in [
            "--spec mtp --draft-tokens 6",
            "--expert-residency host",
            "--ngram-residency ram",
            "--max-context 131072",
            "--vision",
            "--kv-dtype rk8v4",
        ] {
            assert!(args.contains(want), "{want} missing in {args}");
        }
        assert!(
            !args.contains("SECRET"),
            "the key must not show in the process list"
        );
        assert_eq!(secret_text(EngineKind::Ninfer, "K"), "api-key = K\n");

        let hy4 = Profile {
            ngram_table: None,
            ngram_residency: Some("ram-hot".into()),
            spec: Some("dfly2".into()),
            draft_tokens: None,
            ..prof.clone()
        };
        let hy4_args = launch_args(&cfg, &hy4, 47811, "SECRET", &secret)
            .unwrap()
            .join(" ");
        for want in [
            "--ngram-residency ram-hot",
            "--expert-residency host",
            "--spec dfly2",
            "--vision",
        ] {
            assert!(hy4_args.contains(want), "{want} missing in {hy4_args}");
        }
        assert!(
            !hy4_args.contains("--ngram-table"),
            "embedded engram must not pass --ngram-table: {hy4_args}"
        );
        assert!(
            !hy4_args.contains("--kv-capacity"),
            "must leave --kv-capacity to ninfer-serve auto sizing: {hy4_args}"
        );
        assert!(hy4_args.contains("--max-context 131072"));
    }

    #[test]
    fn startup_log_preserves_error_before_usage_dump() {
        let mut log = EngineLog::default();
        record_line(&mut log, true, "error: missing --ngram-table".into());
        record_line(&mut log, true, "usage: ninfer-serve <model.ninfer>".into());
        for i in 0..40 {
            record_line(&mut log, true, format!("  --flag-{i} description"));
        }
        record_line(&mut log, true, "NOTES".into());
        record_line(&mut log, true, "Host state=8 slots, Host KV=8192 MiB.".into());
        assert_eq!(format_startup_log(&log), "error: missing --ngram-table");
    }

    #[test]
    fn ninfer_spec_none_omits_draft_tokens() {
        let dir = tempfile::tempdir().unwrap();
        let p = test_paths(dir.path());
        std::fs::create_dir_all(&p.config).unwrap();
        std::fs::write(
            p.config.join("config.toml"),
            format!("[models]\ndirs = [{:?}]\n", dir.path()),
        )
        .unwrap();
        let cfg = Config::load(&p).unwrap();
        let mut prof: Profile = Config::template(EngineKind::Ninfer).try_into().unwrap();
        prof.model = "model.ninfer".into();
        prof.vision = true;
        let secret = dir.path().join("k");
        std::fs::write(dir.path().join(&prof.model), "").unwrap();

        let no_spec = Profile {
            spec: Some("none".into()),
            draft_tokens: Some(6),
            ..prof.clone()
        };
        let no_spec_args = launch_args(&cfg, &no_spec, 47811, "SECRET", &secret)
            .unwrap()
            .join(" ");
        assert!(
            no_spec_args.contains("--spec none") && !no_spec_args.contains("--draft-tokens"),
            "{no_spec_args}"
        );

        let basalt = Profile {
            engine: EngineKind::Basalt,
            ngram_residency: Some("ram".into()),
            kv_dtype: Some("int8".into()),
            ..prof.clone()
        };
        let args = launch_args(&cfg, &basalt, 1, "SECRET", &secret)
            .unwrap()
            .join(" ");
        assert!(
            args.starts_with("serve --model ")
                && args.contains("--ple-io ram")
                && args.contains("--kv int8")
                && args.contains("--vision dynamic")
        );
        assert!(
            !args.contains("SECRET") && !args.contains("--spec"),
            "{args}"
        );

        let mut warmer = prof.clone();
        warmer
            .sampling
            .direct
            .insert("temperature".into(), 2.0.into());
        warmer.system_prompt = Some("hi".into());
        assert_eq!(
            launch_part(&warmer),
            launch_part(&prof),
            "new sampling or prompts must not reload the model"
        );
        assert_ne!(
            launch_part(&Profile {
                ctx: 4096,
                ..prof.clone()
            }),
            launch_part(&prof)
        );
    }

    #[tokio::test]
    async fn client_chat_handles_split_sse_truncation_and_http_errors() {
        use tokio::io::{AsyncReadExt, AsyncWriteExt};
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let server = tokio::spawn(async move {
            for mode in ["split", "eof", "err"] {
                let (mut sock, _) = listener.accept().await.unwrap();
                let mut buf = [0u8; 4096];
                let _ = sock.read(&mut buf).await.unwrap();
                match mode {
                    "split" => {
                        sock.write_all(
                            b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n",
                        )
                        .await
                        .unwrap();
                        let parts = [
                            "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"think\"}}]}\n\n",
                            "data: {\"choices\":[{\"delta\":{\"content\":\"he",
                            "llo\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"name\":\"grep\",\"arguments\":\"{}\"}}]}}]}\n\n",
                            "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":2}}\n\n",
                            "data: [DONE]\n\n",
                        ];
                        for p in parts {
                            sock.write_all(p.as_bytes()).await.unwrap();
                            sock.flush().await.unwrap();
                            tokio::time::sleep(Duration::from_millis(5)).await;
                        }
                    }
                    "eof" => {
                        sock.write_all(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\ndata: {\"choices\":[{\"delta\":{\"content\":\"cut\"}}]}\n\n").await.unwrap();
                    }
                    _ => {
                        let body = r#"{"error":{"message":"bad request"}}"#;
                        sock.write_all(
                            format!(
                                "HTTP/1.1 400 Bad Request\r\nContent-Length: {}\r\n\r\n{body}",
                                body.len()
                            )
                            .as_bytes(),
                        )
                        .await
                        .unwrap();
                    }
                }
            }
        });
        let client = Client {
            http: reqwest::Client::new(),
            base: format!("http://{addr}"),
            key: "k".into(),
            model: "m".into(),
        };
        let reply = client.chat(json!({}), |_| ()).await.unwrap();
        assert_eq!(
            (
                reply.reasoning.as_str(),
                reply.text.as_str(),
                reply.prompt_tokens,
                reply.output_tokens
            ),
            ("think", "hello", 5, 2)
        );
        assert_eq!(reply.tools.len(), 1);
        assert!(
            reply.tools[0].id.starts_with("call_")
                && reply.tools[0].name == "grep"
                && reply.tools[0].args == "{}"
        );
        assert!(
            client
                .chat(json!({}), |_| ())
                .await
                .unwrap_err()
                .to_string()
                .contains("middle of a reply")
        );
        assert!(
            client
                .chat(json!({}), |_| ())
                .await
                .unwrap_err()
                .to_string()
                .contains("bad request")
        );
        server.await.unwrap();
    }

    #[tokio::test]
    async fn missing_model_does_not_bump_failure_backoff() {
        let dir = tempfile::tempdir().unwrap();
        let p = test_paths(dir.path());
        std::fs::create_dir_all(&p.config).unwrap();
        std::fs::write(
            p.config.join("config.toml"),
            "[engines]\nninfer = \"/bin/true\"\n",
        )
        .unwrap();
        let cfg = Config::load(&p).unwrap();
        let mut prof: Profile = Config::template(EngineKind::Ninfer).try_into().unwrap();
        prof.model = "missing.ninfer".into();
        let sup = Supervisor::new(p, |_| ());
        assert!(sup.ensure(&cfg, "test-model", &prof).await.is_err());
        assert_eq!(sup.failures.lock().unwrap().1, 0);
    }
}
