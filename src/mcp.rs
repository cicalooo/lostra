//! A stdio MCP client: newline-delimited JSON-RPC, tools only, with pagination and live catalog refresh.
use crate::config::{McpServer, expand};
use crate::engine::Group;
use anyhow::{Context, Result, bail};
use serde_json::{Value, json};
use std::collections::{BTreeMap, HashMap, VecDeque};
use std::process::Stdio;
use std::sync::{Arc, Mutex as StdMutex, RwLock as StdRwLock};
use std::time::Duration;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader, Lines};
use tokio::process::{Child, ChildStdin, ChildStdout, Command};
use tokio::sync::Mutex;

const MAX_TOOL_PAGES: usize = 64;
const STDERR_LINES: usize = 5;

struct Server {
    _group: Group,
    _child: Child,
    stdin: ChildStdin,
    lines: Lines<BufReader<ChildStdout>>,
    stderr: Arc<StdMutex<VecDeque<String>>>,
    next: u64,
    instructions: Option<String>,
    tools_dirty: bool,
}

enum CallError {
    /// Server replied with a JSON-RPC error object; the connection is still healthy.
    Rpc(anyhow::Error),
    /// Transport/EOF/framing error; the server must be restarted on next call.
    Transport(anyhow::Error),
}

impl From<CallError> for anyhow::Error {
    fn from(e: CallError) -> Self {
        match e {
            CallError::Rpc(err) | CallError::Transport(err) => err,
        }
    }
}

fn stderr_tail(buf: &StdMutex<VecDeque<String>>) -> String {
    let guard = buf.lock().unwrap_or_else(|e| e.into_inner());
    if guard.is_empty() {
        String::new()
    } else {
        format!(": {}", guard.iter().cloned().collect::<Vec<_>>().join(" | "))
    }
}

impl Server {
    async fn start(cfg: &McpServer) -> Result<Self> {
        let mut child = Command::new(expand(&cfg.command))
            .args(&cfg.args)
            .envs(&cfg.env)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .process_group(0)
            .kill_on_drop(true)
            .spawn()
            .with_context(|| format!("start {}", cfg.command))?;
        let group = Group::of(&child);
        let stdin = child.stdin.take().context("no stdin")?;
        let lines = BufReader::new(child.stdout.take().context("no stdout")?).lines();
        let stderr = Arc::new(StdMutex::new(VecDeque::with_capacity(STDERR_LINES)));
        if let Some(err) = child.stderr.take() {
            let buf = stderr.clone();
            tokio::spawn(async move {
                let mut err_lines = BufReader::new(err).lines();
                while let Ok(Some(line)) = err_lines.next_line().await {
                    let trimmed = line.trim();
                    if trimmed.is_empty() {
                        continue;
                    }
                    let mut guard = buf.lock().unwrap_or_else(|e| e.into_inner());
                    if guard.len() == STDERR_LINES {
                        guard.pop_front();
                    }
                    guard.push_back(trimmed.to_string());
                }
            });
        }
        let mut server = Server { _group: group, _child: child, stdin, lines, stderr, next: 0, instructions: None, tools_dirty: false };
        let hello = json!({"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "lostra", "version": env!("CARGO_PKG_VERSION")}});
        let init = server.call("initialize", hello).await?;
        server.instructions = init["instructions"].as_str().map(str::to_string).filter(|s| !s.trim().is_empty());
        server.send(json!({"jsonrpc": "2.0", "method": "notifications/initialized"})).await?;
        Ok(server)
    }

    async fn send(&mut self, v: Value) -> Result<()> {
        self.stdin.write_all(format!("{v}\n").as_bytes()).await?;
        Ok(self.stdin.flush().await?)
    }

    async fn call(&mut self, method: &str, params: Value) -> std::result::Result<Value, CallError> {
        self.next += 1;
        let id = self.next;
        self.send(json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params}))
            .await
            .map_err(CallError::Transport)?;
        loop {
            let line = match self.lines.next_line().await {
                Ok(Some(line)) => line,
                Ok(None) => return Err(CallError::Transport(anyhow::anyhow!("the MCP server exited{}", stderr_tail(&self.stderr)))),
                Err(e) => return Err(CallError::Transport(anyhow::anyhow!("MCP read error: {e}{}", stderr_tail(&self.stderr)))),
            };
            let Ok(v) = serde_json::from_str::<Value>(&line) else { continue };
            if v.get("method").and_then(Value::as_str) == Some("notifications/tools/list_changed") {
                self.tools_dirty = true;
            } else if v.get("method").is_some() && v.get("id").is_some() {
                let refuse = json!({"jsonrpc": "2.0", "id": v["id"], "error": {"code": -32601, "message": "not supported"}});
                self.send(refuse).await.map_err(CallError::Transport)?;
            } else if v["id"] == json!(id) {
                if let Some(e) = v.get("error").filter(|e| !e.is_null()) {
                    return Err(CallError::Rpc(anyhow::anyhow!("{}", e["message"].as_str().unwrap_or("MCP error"))));
                }
                return Ok(v["result"].clone());
            }
        }
    }

    async fn list_tools(&mut self, server_name: &str) -> Result<(Vec<Value>, Vec<String>)> {
        let mut retried = false;
        loop {
            let mut cursor: Option<String> = None;
            let mut specs = Vec::new();
            let mut problems = Vec::new();
            let mut restart = false;
            for _ in 0..MAX_TOOL_PAGES {
                let params = match &cursor {
                    Some(c) => json!({"cursor": c}),
                    None => json!({}),
                };
                let page = match self.call("tools/list", params).await {
                    Ok(page) => page,
                    Err(_) if cursor.is_some() && !retried => {
                        retried = true;
                        restart = true;
                        break;
                    }
                    Err(e) => return Err(e.into()),
                };
                for t in page["tools"].as_array().into_iter().flatten() {
                    let raw_name = t["name"].as_str().unwrap_or("");
                    if raw_name.is_empty() {
                        problems.push(format!("{server_name}: tool with empty name skipped"));
                        continue;
                    }
                    let full = format!("{server_name}__{raw_name}");
                    if !full.chars().all(|c| c.is_ascii_alphanumeric() || "_-".contains(c)) {
                        problems.push(format!("{full}: unusable tool name"));
                        continue;
                    }
                    let schema = t
                        .get("inputSchema")
                        .filter(|s| s.is_object())
                        .cloned()
                        .unwrap_or_else(|| json!({"type": "object", "properties": {}}));
                    specs.push(json!({"type": "function", "function": {"name": full,
                        "description": t["description"].as_str().unwrap_or(""), "parameters": schema}}));
                }
                cursor = page["nextCursor"].as_str().filter(|c| !c.is_empty()).map(str::to_string);
                if cursor.is_none() {
                    return Ok((specs, problems));
                }
            }
            if !restart {
                problems.push(format!("MCP server {server_name}: tool list exceeded {MAX_TOOL_PAGES} pages"));
                return Ok((specs, problems));
            }
        }
    }
}

#[derive(Default)]
pub struct Mcp {
    servers: HashMap<String, Mutex<Option<Server>>>,
    configs: HashMap<String, McpServer>,
    tools: StdRwLock<BTreeMap<String, Vec<Value>>>,
    instructions: HashMap<String, String>,
    pub problems: Vec<String>,
}

impl Mcp {
    pub async fn connect_servers(servers: &BTreeMap<String, McpServer>) -> Self {
        let mut mcp = Mcp::default();
        for (name, server) in servers {
            let timeout = Duration::from_secs(server.startup_timeout_seconds.unwrap_or(20).max(1));
            let start = async {
                let mut s = Server::start(server).await?;
                let (specs, probs) = s.list_tools(name).await?;
                anyhow::Ok((s, specs, probs))
            };
            match tokio::time::timeout(timeout, start).await {
                Ok(Ok((s, specs, probs))) => {
                    mcp.problems.extend(probs);
                    if let Some(inst) = s.instructions.clone() {
                        mcp.instructions.insert(name.clone(), inst);
                    }
                    mcp.tools.write().unwrap_or_else(|e| e.into_inner()).insert(name.clone(), specs);
                    mcp.servers.insert(name.clone(), Mutex::new(Some(s)));
                    mcp.configs.insert(name.clone(), server.clone());
                }
                Ok(Err(e)) => mcp.problems.push(format!("MCP server {name}: {e:#}")),
                Err(_) => mcp.problems.push(format!("MCP server {name}: no answer in {} s", timeout.as_secs())),
            }
        }
        mcp
    }

    /// OpenAI tool definitions, named server__tool, in deterministic server order.
    pub fn tools(&self) -> Vec<Value> {
        self.tools
            .read()
            .unwrap_or_else(|e| e.into_inner())
            .values()
            .flatten()
            .cloned()
            .collect()
    }

    pub fn has_server(&self, name: &str) -> bool {
        self.servers.contains_key(name)
    }

    pub fn instructions(&self, name: &str) -> Option<&str> {
        self.instructions.get(name).map(String::as_str)
    }

    pub fn timeout_seconds(&self, full: &str) -> Option<u64> {
        let (server, _) = full.split_once("__")?;
        self.configs.get(server)?.timeout_seconds
    }

    pub async fn call(&self, full: &str, args: &Value) -> Result<String> {
        let (server, tool) = full.split_once("__").context("not an MCP tool")?;
        let mut slot = self.servers.get(server).context("no such MCP server")?.lock().await;
        // Taken out while in use: a cancelled call leaves the pipe out of step, so the next call starts a fresh server.
        let mut s = match slot.take() {
            Some(s) => s,
            None => {
                let mut fresh = Server::start(&self.configs[server]).await?;
                if let Ok((specs, _)) = fresh.list_tools(server).await {
                    self.tools.write().unwrap_or_else(|e| e.into_inner()).insert(server.to_string(), specs);
                }
                fresh
            }
        };
        let v = match s.call("tools/call", json!({"name": tool, "arguments": args})).await {
            Ok(v) => v,
            Err(CallError::Rpc(e)) => {
                // Keep the warm server alive on application-level JSON-RPC errors.
                *slot = Some(s);
                return Err(e);
            }
            Err(CallError::Transport(e)) => return Err(e),
        };
        if s.tools_dirty {
            s.tools_dirty = false;
            if let Ok((specs, _)) = s.list_tools(server).await {
                self.tools.write().unwrap_or_else(|e| e.into_inner()).insert(server.to_string(), specs);
            }
        }
        *slot = Some(s);
        let text: Vec<&str> = v["content"].as_array().into_iter().flatten().filter_map(|c| c["text"].as_str()).collect();
        let mut text = text.join("\n");
        if text.is_empty()
            && let Some(structured) = v.get("structuredContent").filter(|c| !c.is_null())
        {
            text = serde_json::to_string_pretty(structured)?;
        }
        if v["isError"] == json!(true) {
            bail!("{}", if text.is_empty() { "MCP tool error" } else { &text });
        }
        Ok(text)
    }
}
