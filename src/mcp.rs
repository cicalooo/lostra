//! A stdio MCP client: newline-delimited JSON-RPC, tools only.
use crate::config::{Config, McpServer, Permission, expand};
use anyhow::{Context, Result, bail};
use serde_json::{Value, json};
use std::collections::HashMap;
use std::process::Stdio;
use std::time::Duration;
use tokio::io::{AsyncBufReadExt, AsyncWriteExt, BufReader, Lines};
use tokio::process::{Child, ChildStdin, ChildStdout, Command};
use tokio::sync::Mutex;

struct Server {
    _child: Child,
    stdin: ChildStdin,
    lines: Lines<BufReader<ChildStdout>>,
    next: u64,
}

impl Server {
    async fn start(cfg: &McpServer) -> Result<Self> {
        let mut child = Command::new(expand(&cfg.command))
            .args(&cfg.args)
            .envs(&cfg.env)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .kill_on_drop(true)
            .spawn()
            .with_context(|| format!("start {}", cfg.command))?;
        let stdin = child.stdin.take().context("no stdin")?;
        let lines = BufReader::new(child.stdout.take().context("no stdout")?).lines();
        let mut server = Server { _child: child, stdin, lines, next: 0 };
        let hello = json!({"protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "lostra", "version": env!("CARGO_PKG_VERSION")}});
        server.call("initialize", hello).await?;
        server.send(json!({"jsonrpc": "2.0", "method": "notifications/initialized"})).await?;
        Ok(server)
    }

    async fn send(&mut self, v: Value) -> Result<()> {
        self.stdin.write_all(format!("{v}\n").as_bytes()).await?;
        Ok(self.stdin.flush().await?)
    }

    async fn call(&mut self, method: &str, params: Value) -> Result<Value> {
        self.next += 1;
        let id = self.next;
        self.send(json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params})).await?;
        loop {
            let line = self.lines.next_line().await?.context("the MCP server exited")?;
            let Ok(v) = serde_json::from_str::<Value>(&line) else { continue };
            if v.get("method").is_some() && v.get("id").is_some() {
                let refuse = json!({"jsonrpc": "2.0", "id": v["id"], "error": {"code": -32601, "message": "not supported"}});
                self.send(refuse).await?;
            } else if v["id"] == json!(id) {
                if let Some(e) = v.get("error") {
                    bail!("{}", e["message"].as_str().unwrap_or("MCP error"));
                }
                return Ok(v["result"].clone());
            }
        }
    }
}

#[derive(Default)]
pub struct Mcp {
    servers: HashMap<String, Mutex<Option<Server>>>,
    configs: HashMap<String, McpServer>,
    /// OpenAI tool definitions, named server__tool.
    pub tools: Vec<Value>,
    pub problems: Vec<String>,
}

impl Mcp {
    pub async fn connect(cfg: &Config) -> Self {
        let mut mcp = Mcp::default();
        for (name, server) in cfg.mcp.iter().filter(|s| s.1.permission != Permission::Deny) {
            let start = async {
                let mut s = Server::start(server).await?;
                let tools = s.call("tools/list", json!({})).await?;
                anyhow::Ok((s, tools))
            };
            match tokio::time::timeout(Duration::from_secs(20), start).await {
                Ok(Ok((s, list))) => {
                    for t in list["tools"].as_array().into_iter().flatten() {
                        let full = format!("{name}__{}", t["name"].as_str().unwrap_or(""));
                        if !full.chars().all(|c| c.is_ascii_alphanumeric() || "_-".contains(c)) {
                            mcp.problems.push(format!("{full}: unusable tool name"));
                            continue;
                        }
                        mcp.tools.push(json!({"type": "function", "function": {"name": full,
                            "description": t["description"].as_str().unwrap_or(""), "parameters": t["inputSchema"]}}));
                    }
                    mcp.servers.insert(name.clone(), Mutex::new(Some(s)));
                    mcp.configs.insert(name.clone(), server.clone());
                }
                Ok(Err(e)) => mcp.problems.push(format!("MCP server {name}: {e:#}")),
                Err(_) => mcp.problems.push(format!("MCP server {name}: no answer in 20 s")),
            }
        }
        mcp
    }

    pub async fn call(&self, full: &str, args: &Value) -> Result<String> {
        let (server, tool) = full.split_once("__").context("not an MCP tool")?;
        let mut slot = self.servers.get(server).context("no such MCP server")?.lock().await;
        // Taken out while in use: a cancelled call leaves the pipe out of step, so the next call starts a fresh server.
        let mut s = match slot.take() {
            Some(s) => s,
            None => Server::start(&self.configs[server]).await?,
        };
        let v = s.call("tools/call", json!({"name": tool, "arguments": args})).await?;
        *slot = Some(s);
        let text: Vec<&str> = v["content"].as_array().into_iter().flatten().filter_map(|c| c["text"].as_str()).collect();
        let text = text.join("\n");
        if v["isError"] == json!(true) {
            bail!("{text}");
        }
        Ok(text)
    }
}
