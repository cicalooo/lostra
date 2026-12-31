//! Length-prefixed JSON-RPC 2.0 between the TUI and the daemon.
use crate::engine::State;
use crate::store::{Message, Session};
use anyhow::{Result, bail};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt};

const MAX_FRAME: u32 = 256 << 20;

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
pub struct Approval {
    pub id: String,
    pub session: String,
    pub tool: String,
    pub args: Value,
    pub preview: String,
    /// Folders that saying yes opens, because the call reaches outside the open ones.
    #[serde(default)]
    pub folders: Vec<String>,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum Event {
    Engine {
        state: State,
    },
    Locked,
    Unlocked,
    Session {
        data: Session,
    },
    Deleted {
        session: String,
    },
    TurnStart {
        session: String,
    },
    Text {
        session: String,
        text: String,
    },
    Reasoning {
        session: String,
        text: String,
    },
    Progress {
        session: String,
        done: u64,
        total: u64,
    },
    Metrics {
        session: String,
        tokens: u64,
        tps: f64,
        draft_n: u64,
        draft_accepted: u64,
    },
    ToolName {
        session: String,
        name: String,
    },
    Message {
        session: String,
        data: Message,
    },
    Approval {
        data: Approval,
    },
    ApprovalDone {
        id: String,
    },
    Compacting {
        session: String,
    },
    Compacted {
        session: String,
        what: String,
        turns: usize,
        saved: usize,
    },
    TurnEnd {
        session: String,
        error: Option<String>,
    },
    Notice {
        text: String,
    },
    /// Events were dropped because this client read too slowly; it should load its view again.
    Resync,
}

pub async fn write(out: &mut (impl AsyncWrite + Unpin), v: &Value) -> Result<()> {
    let bytes = serde_json::to_vec(v)?;
    if bytes.len() > MAX_FRAME as usize {
        bail!("frame of {} bytes is too large", bytes.len());
    }
    out.write_u32(bytes.len().try_into()?).await?;
    out.write_all(&bytes).await?;
    Ok(out.flush().await?)
}

/// None when the other side closed the connection between frames.
pub async fn read(input: &mut (impl AsyncRead + Unpin)) -> Result<Option<Value>> {
    let len = match input.read_u32().await {
        Ok(len) => len,
        Err(e) if e.kind() == std::io::ErrorKind::UnexpectedEof => return Ok(None),
        Err(e) => return Err(e.into()),
    };
    if len > MAX_FRAME {
        bail!("frame of {len} bytes is too large");
    }
    let mut bytes = vec![0; len as usize];
    input.read_exact(&mut bytes).await?;
    Ok(Some(serde_json::from_slice(&bytes)?))
}

pub fn request(id: u64, method: &str, params: Value) -> Value {
    json!({"jsonrpc": "2.0", "id": id, "method": method, "params": params})
}

pub fn response(id: &Value, result: Result<Value>) -> Value {
    match result {
        Ok(v) => json!({"jsonrpc": "2.0", "id": id, "result": v}),
        Err(e) => {
            json!({"jsonrpc": "2.0", "id": id, "error": {"code": -32000, "message": format!("{e:#}")}})
        }
    }
}

pub fn event(e: &Event) -> Value {
    json!({"jsonrpc": "2.0", "method": "event", "params": e})
}
