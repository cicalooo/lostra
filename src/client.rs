use crate::config::Paths;
use crate::proto::{self, Event};
use anyhow::{Context, Result, anyhow, bail};
use serde_json::Value;
use std::collections::HashMap;
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;
use tokio::net::UnixStream;
use tokio::sync::{mpsc, oneshot};

type Waiting = Arc<Mutex<Option<HashMap<u64, oneshot::Sender<Result<Value>>>>>>;

#[derive(Clone)]
pub struct Client {
    out: mpsc::UnboundedSender<Value>,
    waiting: Waiting,
    next: Arc<AtomicU64>,
}

impl Client {
    /// Connect to an already running lostrad without starting one.
    pub async fn try_connect(paths: &Paths) -> Option<(Self, mpsc::UnboundedReceiver<Event>)> {
        UnixStream::connect(paths.socket()).await.ok().map(Self::over)
    }

    /// Connect to lostrad, starting it first if it is not running.
    pub async fn connect(paths: &Paths) -> Result<(Self, mpsc::UnboundedReceiver<Event>)> {
        if let Some(c) = Self::try_connect(paths).await {
            return Ok(c);
        }
        start_daemon()?;
        for _ in 0..100 {
            tokio::time::sleep(Duration::from_millis(50)).await;
            if let Some(c) = Self::try_connect(paths).await {
                return Ok(c);
            }
        }
        bail!("lostrad did not start; try `lostrad` in another terminal or `journalctl --user -u lostrad`")
    }

    fn over(stream: UnixStream) -> (Self, mpsc::UnboundedReceiver<Event>) {
        let (mut read, mut write) = stream.into_split();
        let (out, mut outgoing) = mpsc::unbounded_channel::<Value>();
        let (events_in, events) = mpsc::unbounded_channel();
        let waiting: Waiting = Arc::new(Mutex::new(Some(HashMap::new())));
        tokio::spawn(async move {
            while let Some(v) = outgoing.recv().await {
                if proto::write(&mut write, &v).await.is_err() {
                    break;
                }
            }
        });
        let answers = waiting.clone();
        tokio::spawn(async move {
            while let Ok(Some(v)) = proto::read(&mut read).await {
                if v["method"] == "event" {
                    match serde_json::from_value(v["params"].clone()) {
                        Ok(e) => {
                            let _ = events_in.send(e);
                        }
                        Err(err) => {
                            let _ = events_in.send(Event::Notice { text: format!("ignored unreadable daemon event: {err}") });
                        }
                    }
                } else if let Some(id) = v["id"].as_u64()
                    && let Some(tx) = answers.lock().unwrap().as_mut().and_then(|w| w.remove(&id))
                {
                    let _ = tx.send(match v.get("error") {
                        Some(e) => Err(anyhow!("{}", e["message"].as_str().unwrap_or("unknown error"))),
                        None => Ok(v["result"].clone()),
                    });
                }
            }
            // Dropping the senders fails every call that is still waiting.
            answers.lock().unwrap().take();
        });
        (Self { out, waiting, next: Arc::new(AtomicU64::new(1)) }, events)
    }

    pub async fn call(&self, method: &str, params: Value) -> Result<Value> {
        let id = self.next.fetch_add(1, Ordering::Relaxed);
        let (tx, rx) = oneshot::channel();
        self.waiting.lock().unwrap().as_mut().context("lostrad closed the connection")?.insert(id, tx);
        if self.out.send(proto::request(id, method, params)).is_err() {
            if let Some(map) = self.waiting.lock().unwrap().as_mut() {
                map.remove(&id);
            }
            bail!("lostrad closed the connection");
        }
        rx.await.context("lostrad closed the connection")?
    }

    pub async fn get<T: serde::de::DeserializeOwned>(&self, method: &str, params: Value) -> Result<T> {
        Ok(serde_json::from_value(self.call(method, params).await?)?)
    }

    #[cfg(test)]
    pub(crate) fn dummy() -> Self {
        let (out, _) = mpsc::unbounded_channel();
        Self { out, waiting: Arc::new(Mutex::new(None)), next: Arc::new(AtomicU64::new(1)) }
    }
}

fn start_daemon() -> Result<()> {
    let quiet = |c: &mut Command| c.stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::null()).status().is_ok_and(|s| s.success());
    // Tests and private setups point XDG_RUNTIME_DIR elsewhere; systemd would start the daemon for the real one.
    let real = format!("/run/user/{}", unsafe { libc::getuid() });
    if std::env::var("XDG_RUNTIME_DIR").is_ok_and(|d| d == real) && quiet(Command::new("systemctl").args(["--user", "start", "lostrad.service"])) {
        return Ok(());
    }
    let beside = std::env::current_exe()?.with_file_name("lostrad");
    let mut command = Command::new(if beside.exists() { beside } else { "lostrad".into() });
    unsafe {
        use std::os::unix::process::CommandExt;
        // Its own session, so closing the terminal does not take it down.
        command.pre_exec(|| {
            libc::setsid();
            Ok(())
        });
    }
    command.stdin(Stdio::null()).stdout(Stdio::null()).stderr(Stdio::null()).spawn().context("lostrad is not installed")?;
    Ok(())
}
