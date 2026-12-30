//! Runs the real lostrad against a scripted engine. No model is involved.
use lostra::client::Client;
use lostra::config::Paths;
use lostra::proto::{Approval, Event};
use serde_json::{Value, json};
use std::path::Path;
use std::process::{Child, Command};
use std::time::Duration;
use tokio::sync::mpsc::UnboundedReceiver;

struct Rig {
    dir: tempfile::TempDir,
    paths: Paths,
    daemon: Child,
    client: Option<Client>,
    events: UnboundedReceiver<Event>,
}

impl Drop for Rig {
    fn drop(&mut self) {
        let _ = Command::new("kill").arg(self.daemon.id().to_string()).status();
        let _ = self.daemon.wait();
    }
}

fn spawn(dir: &Path) -> Child {
    spawn_env(dir, &[])
}

fn spawn_env(dir: &Path, extra: &[(&str, &str)]) -> Child {
    let mut cmd = Command::new(env!("CARGO_BIN_EXE_lostrad"));
    cmd.env("XDG_CONFIG_HOME", dir.join("c"))
        .env("XDG_DATA_HOME", dir.join("d"))
        .env("XDG_RUNTIME_DIR", dir.join("r"));
    for (k, v) in extra {
        cmd.env(k, v);
    }
    cmd.spawn().unwrap()
}

async fn connect(paths: &Paths) -> (Client, UnboundedReceiver<Event>) {
    for _ in 0..100 {
        if paths.socket().exists()
            && let Ok(c) = Client::connect(paths).await
        {
            return c;
        }
        tokio::time::sleep(Duration::from_millis(30)).await;
    }
    panic!("lostrad did not start");
}

async fn rig(ctx: usize) -> Rig {
    let dir = tempfile::tempdir().unwrap();
    let d = dir.path();
    let paths = Paths { config: d.join("c/lostra"), data: d.join("d/lostra"), runtime: d.join("r/lostra") };
    std::fs::create_dir_all(paths.config.join("profiles")).unwrap();
    std::fs::create_dir_all(d.join("root")).unwrap();
    std::fs::create_dir_all(d.join("r")).unwrap();
    std::fs::write(d.join("fake.ninfer"), "").unwrap();
    let engine = concat!(env!("CARGO_MANIFEST_DIR"), "/tests/fake_engine.py");
    let mcp = concat!(env!("CARGO_MANIFEST_DIR"), "/tests/fake_mcp.py");
    std::fs::write(
        paths.config.join("config.toml"),
        format!(
            "[session]\ndefault_profile = \"fake\"\n[security]\nunlock = [\"passphrase\"]\n[tools]\nroots = [{:?}]\n[models]\ndirs = [{d:?}]\n[engines]\nninfer = {engine:?}\n[mcp.demo]\ncommand = {mcp:?}\npermission = \"allow\"\n[skills]\ndirs = []\n",
            d.join("root")
        ),
    )
    .unwrap();
    let profile = format!("engine = \"ninfer\"\nmodel = \"fake.ninfer\"\nctx = {ctx}\nvision = true\n[sampling.thinking]\ntemperature = 1.0\n[sampling.direct]\ntemperature = 0.7\n");
    std::fs::write(paths.config.join("profiles/fake.toml"), profile).unwrap();
    let daemon = spawn(d);
    let (client, events) = connect(&paths).await;
    Rig { dir, paths, daemon, client: Some(client), events }
}

impl Rig {
    fn client(&self) -> &Client {
        self.client.as_ref().unwrap()
    }
    async fn call(&self, method: &str, p: Value) -> Value {
        self.client().call(method, p).await.unwrap_or_else(|e| panic!("{method}: {e:#}"))
    }
    async fn session(&self) -> String {
        self.call("vault.create", json!({"passphrase": "correct horse"})).await;
        self.call("session.create", json!({})).await["id"].as_str().unwrap().into()
    }
    /// Wait for the end of the turn; answer approvals with `allow`.
    async fn turn_end(&mut self, allow: bool) -> (Option<String>, Vec<Approval>) {
        let mut asked = Vec::new();
        loop {
            let e = tokio::time::timeout(Duration::from_secs(30), self.events.recv()).await.expect("timed out").unwrap();
            match e {
                Event::TurnEnd { error, .. } => return (error, asked),
                Event::Approval { data } => {
                    self.call("approve", json!({"id": data.id, "allow": allow})).await;
                    asked.push(data);
                }
                _ => {}
            }
        }
    }
    async fn say(&mut self, id: &str, text: &str) -> Option<String> {
        self.call("send", json!({"session": id, "text": text})).await;
        self.turn_end(true).await.0
    }
    async fn last(&self, id: &str) -> String {
        let v = self.call("session.get", json!({"session": id})).await;
        let m = v["messages"].as_array().unwrap().last().unwrap().clone();
        serde_json::from_value::<lostra::store::Message>(m).unwrap().text()
    }
}

#[tokio::test]
async fn chat_branch_lock_and_unlock() {
    let mut r = rig(32_768).await;
    assert!(r.client().call("sessions", json!({})).await.is_err(), "locked before a vault exists");
    let id = r.session().await;
    assert_eq!(r.say(&id, "hello").await, None);
    assert_eq!(r.last(&id).await, "echo: hello");
    let v = r.call("session.get", json!({"session": id})).await;
    let (question, answer) = (v["messages"][0]["id"].clone(), v["messages"][1]["id"].clone());
    assert_eq!(v["messages"][1]["parts"][0]["type"], "reasoning");

    r.call("regenerate", json!({"session": id, "message": answer})).await;
    assert_eq!(r.turn_end(true).await.0, None);
    r.call("send", json!({"session": id, "text": "edited", "edit": question})).await;
    assert_eq!(r.turn_end(true).await.0, None);
    assert_eq!(r.last(&id).await, "echo: edited");
    r.call("session.goto", json!({"session": id, "message": answer})).await;
    let v = r.call("session.get", json!({"session": id})).await;
    assert_eq!((&v["siblings"][question.as_str().unwrap()], &v["siblings"][answer.as_str().unwrap()]), (&json!([1, 2]), &json!([1, 2])));

    r.call("lock", json!({})).await;
    assert!(r.client().call("session.get", json!({"session": id})).await.is_err());
    assert!(r.client().call("unlock", json!({"passphrase": "wrong one"})).await.is_err());
    r.call("unlock", json!({"passphrase": "correct horse"})).await;
    assert_eq!(r.call("search", json!({"query": "edit"})).await.as_array().unwrap().len(), 2);

    // A second daemon for the same user must refuse to start.
    assert!(!spawn(r.dir.path()).wait().unwrap().success());
    // Nothing the user typed is on disk in plain text, apart from the fake engine's own log.
    let raw = std::fs::read(r.paths.data.join("store.db")).unwrap();
    assert!(!raw.windows(6).any(|w| w == b"edited"));
}

#[tokio::test]
async fn tools_ask_run_in_order_and_respect_a_no() {
    let mut r = rig(32_768).await;
    let id = r.session().await;
    let calls = json!([
        {"name": "write_file", "args": {"path": "a.txt", "content": "v1"}},
        {"name": "edit_file", "args": {"path": "a.txt", "old_string": "v1", "new_string": "v2"}},
        {"name": "read_file", "args": {"path": "a.txt"}},
        {"name": "read_file", "args": {"path": "/etc/passwd"}},
    ]);
    r.call("send", json!({"session": id, "text": format!("TOOL {calls}")})).await;
    let (error, asked) = r.turn_end(true).await;
    assert_eq!((error, asked.len()), (None, 3));
    assert_eq!((asked[1].folders.len(), asked[2].folders.as_slice()), (0, ["/etc".to_string()].as_slice()), "a path outside is asked about");
    assert!(asked[1].preview.contains("-v1\n+v2"), "{}", asked[1].preview);
    assert_eq!(std::fs::read_to_string(r.dir.path().join("root/a.txt")).unwrap(), "v2");
    let v = r.call("session.get", json!({"session": id})).await;
    let results: Vec<bool> = v["messages"].as_array().unwrap().iter().filter(|m| m["role"] == "tool").map(|m| m["parts"][0]["ok"] == true).collect();
    assert_eq!(results, [true, true, true, true]);

    let call = json!([{"name": "write_file", "args": {"path": "no.txt", "content": "x"}}]);
    r.call("send", json!({"session": id, "text": format!("TOOL {call}")})).await;
    assert_eq!(r.turn_end(false).await.0, None);
    assert!(!r.dir.path().join("root/no.txt").exists());
}

#[tokio::test]
async fn needle_survives_two_compactions() {
    let mut r = rig(16_384).await;
    let id = r.session().await;
    r.say(&id, "Remember FACT-zebra42 and the path FACT-srv9").await;
    let filler = "lorem ipsum dolor ".repeat(200);
    for i in 0..45 {
        assert_eq!(r.say(&id, &format!("{i} {filler}")).await, None, "turn {i}");
    }
    let v = r.call("session.get", json!({"session": id})).await;
    let summaries = v["compactions"].as_array().unwrap().iter().filter(|c| c["kind"] == "summary").count();
    assert!(summaries >= 2, "only {summaries} summaries");
    assert_eq!(v["messages"].as_array().unwrap().len(), 92, "the stored chat keeps every message");
    r.say(&id, "RECALL").await;
    assert_eq!(r.last(&id).await, "I know FACT-zebra42 FACT-srv9");
}

#[tokio::test]
async fn stop_crash_and_restart() {
    let mut r = rig(32_768).await;
    let id = r.session().await;
    r.call("send", json!({"session": id, "text": "SLOW"})).await;
    while !matches!(r.events.recv().await.unwrap(), Event::Text { .. }) {}
    assert!(r.client().call("send", json!({"session": id, "text": "x"})).await.is_err(), "one turn at a time");
    r.call("cancel", json!({"session": id})).await;
    assert_eq!(r.turn_end(true).await.0.as_deref(), Some("stopped"));
    assert!(r.last(&id).await.starts_with("tick"), "the partial reply is kept");
    assert_eq!(r.say(&id, "CRASH").await, None, "an engine crash before any output is retried");
    assert_eq!(r.last(&id).await, "echo: CRASH");
    assert_eq!(r.call("bench", json!({"tokens": 4000})).await["prompt_tokens"].as_u64().map(|t| t > 2000), Some(true));
}

#[tokio::test]
async fn mcp_tools_and_exports() {
    let mut r = rig(32_768).await;
    let id = r.session().await;
    let calls = json!([{"name": "demo__echo", "args": {"text": "ping"}}, {"name": "demo__fail", "args": {}}]);
    assert_eq!(r.say(&id, &format!("TOOL {calls}")).await, None);
    let v = r.call("session.get", json!({"session": id})).await;
    let results: Vec<&Value> = v["messages"].as_array().unwrap().iter().filter(|m| m["role"] == "tool").map(|m| &m["parts"][0]).collect();
    assert_eq!((&results[0]["text"], &results[0]["ok"]), (&json!("echo ping"), &json!(true)));
    assert_eq!(results[1]["ok"], false);

    let file = r.dir.path().join("out.age");
    let export = json!({"session": id, "path": file, "format": "age", "passphrase": "pw"});
    r.call("export", export.clone()).await;
    assert!(r.client().call("export", export).await.is_err(), "never overwrites a file");
    assert!(std::fs::read(&file).unwrap().starts_with(b"age-encryption.org"));
    let copy = r.call("import", json!({"path": file, "passphrase": "pw"})).await;
    assert_ne!(copy["id"], json!(id));
    let v2 = r.call("session.get", json!({"session": copy["id"]})).await;
    assert_eq!(v2["messages"].as_array().unwrap().len(), v["messages"].as_array().unwrap().len());
}

fn tool(name: &str, args: Value) -> String {
    format!("TOOL {}", json!([{"name": name, "args": args}]))
}

#[tokio::test]
async fn modes_and_opened_folders() {
    let mut r = rig(32_768).await;
    let id = r.session().await;
    let work = r.dir.path().join("work");
    std::fs::create_dir_all(&work).unwrap();
    std::fs::write(work.join("in.txt"), "inside").unwrap();
    let send = |text: String, mode: &str| json!({"session": id, "text": text, "scope": {"mode": mode, "cwd": work}});
    let result = async |r: &Rig| {
        let v = r.call("session.get", json!({"session": id})).await;
        let tools: Vec<Value> = v["messages"].as_array().unwrap().iter().filter(|m| m["role"] == "tool").map(|m| m["parts"][0].clone()).collect();
        tools.last().unwrap().clone()
    };

    // The window's own folder is open and relative paths start there.
    r.call("send", send(tool("read_file", json!({"path": "in.txt"})), "default")).await;
    assert!(r.turn_end(false).await.1.is_empty() && result(&r).await["text"].as_str().unwrap().contains("inside"));

    r.call("send", send(tool("write_file", json!({"path": "plan.txt", "content": "x"})), "plan")).await;
    assert!(r.turn_end(true).await.1.is_empty() && !work.join("plan.txt").exists());
    assert!(result(&r).await["text"].as_str().unwrap().contains("plan mode"));

    r.call("send", send(tool("write_file", json!({"path": r.dir.path().join("yeet.txt"), "content": "x"})), "yeet")).await;
    assert!(r.turn_end(false).await.1.is_empty(), "yeet never asks");
    assert!(r.dir.path().join("yeet.txt").exists());

    // "Always" on a request for a folder opens that folder for the rest of the chat.
    let other = r.dir.path().join("other");
    std::fs::create_dir_all(&other).unwrap();
    std::fs::write(other.join("a"), "far").unwrap();
    for (round, asks) in [(0, 1), (1, 0)] {
        r.call("send", send(tool("read_file", json!({"path": other.join("a")})), "default")).await;
        let mut asked = 0;
        loop {
            match tokio::time::timeout(Duration::from_secs(30), r.events.recv()).await.unwrap().unwrap() {
                Event::Approval { data } => {
                    asked += 1;
                    r.call("approve", json!({"id": data.id, "allow": true, "always": true})).await;
                }
                Event::TurnEnd { .. } => break,
                _ => {}
            }
        }
        assert_eq!(asked, asks, "round {round}");
        assert!(result(&r).await["text"].as_str().unwrap().contains("far"));
    }
}

#[tokio::test]
async fn the_model_goes_with_the_last_window() {
    let mut r = rig(32_768).await;
    let id = r.session().await;
    let processes = |r: &Rig| {
        let model = r.dir.path().join("fake.ninfer").display().to_string();
        String::from_utf8(Command::new("pgrep").args(["-f", &model]).output().unwrap().stdout).unwrap().lines().count()
    };
    r.say(&id, "hi").await;
    for (window, left) in [(None, "ready"), (Some("window.detach"), "ready"), (Some("window.open"), "stopped")] {
        if let Some(last) = window {
            r.call("window.open", json!({})).await;
            r.call(last, json!({})).await;
        }
        r.call("send", json!({"session": id, "text": "SLOW"})).await;
        while !matches!(r.events.recv().await.unwrap(), Event::Text { .. }) {}
        // Like a closed terminal: the connection just ends, in the middle of a reply.
        r.client = None;
        tokio::time::sleep(Duration::from_millis(600)).await;
        let (client, events) = connect(&r.paths).await;
        (r.client, r.events) = (Some(client), events);
        let state = r.call("status", json!({})).await;
        assert_eq!((state["engine"]["state"].as_str(), processes(&r)), (Some(left), usize::from(left == "ready")), "{window:?}");
        if left == "ready" {
            r.call("cancel", json!({"session": id})).await;
            r.turn_end(true).await;
        } else {
            assert_eq!(state["busy"], json!([]));
        }
        assert!(r.last(&id).await.starts_with("tick"), "what was written is kept");
    }
}

#[tokio::test]
async fn closing_the_window_stops_a_model_that_is_still_loading() {
    let mut r = rig(32_768).await;
    let id = r.session().await;
    let model = r.dir.path().join("fake.ninfer");
    let processes = || String::from_utf8(Command::new("pgrep").arg("-f").arg(&model).output().unwrap().stdout).unwrap().lines().count();
    let slow = r.dir.path().join("slowstart");
    std::fs::write(&slow, "").unwrap();
    r.call("window.open", json!({})).await;
    r.call("send", json!({"session": id, "text": "hi"})).await;
    for _ in 0..100 {
        if processes() == 1 {
            break;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    assert_eq!(processes(), 1, "it is loading");
    r.client = None;
    tokio::time::sleep(Duration::from_millis(800)).await;
    assert_eq!(processes(), 0);
    std::fs::remove_file(slow).unwrap();
    let (client, events) = connect(&r.paths).await;
    (r.client, r.events) = (Some(client), events);
    r.say(&id, "again").await;
    assert_eq!(r.last(&id).await, "echo: again", "the next message loads it without a penalty");
}

#[tokio::test]
async fn detaching_last_window_keeps_model_after_another_window_closed() {
    let mut r = rig(32_768).await;
    let id = r.session().await;
    let model = r.dir.path().join("fake.ninfer").display().to_string();
    let processes = || String::from_utf8(Command::new("pgrep").args(["-f", &model]).output().unwrap().stdout).unwrap().lines().count();
    let (second, _) = connect(&r.paths).await;
    r.call("window.open", json!({})).await;
    second.call("window.open", json!({})).await.unwrap();
    r.call("send", json!({"session": id, "text": "SLOW"})).await;
    while !matches!(r.events.recv().await.unwrap(), Event::Text { .. }) {}
    // Closing window 1 sets unload=true; detaching window 2 must clear it.
    r.client = None;
    tokio::time::sleep(Duration::from_millis(100)).await;
    second.call("window.detach", json!({})).await.unwrap();
    drop(second);
    tokio::time::sleep(Duration::from_millis(600)).await;
    let (client, events) = connect(&r.paths).await;
    (r.client, r.events) = (Some(client), events);
    let state = r.call("status", json!({})).await;
    assert_eq!((state["engine"]["state"].as_str(), processes()), (Some("ready"), 1));
    r.cancel_ok(&id).await;
}

impl Rig {
    async fn cancel_ok(&mut self, id: &str) {
        self.call("cancel", json!({"session": id})).await;
        self.turn_end(true).await;
    }
}

#[tokio::test]
async fn undo_compare_prompt_notes_and_context() {
    let mut r = rig(32_768).await;
    let id = r.session().await;
    std::fs::write(
        r.paths.config.join("profiles/fake2.toml"),
        "engine = \"ninfer\"\nmodel = \"fake.ninfer\"\nctx = 16384\nvision = true\n[sampling.thinking]\ntemperature = 1.0\n[sampling.direct]\ntemperature = 0.7\n",
    )
    .unwrap();
    r.call("session.update", json!({"session": id, "system_prompt": "CHAT_SYS", "notes": "MY_NOTE"})).await;
    let calls = json!([
        {"name": "write_file", "args": {"path": "u.txt", "content": "v1"}},
        {"name": "edit_file", "args": {"path": "u.txt", "old_string": "v1", "new_string": "v2"}},
    ]);
    r.call("send", json!({"session": id, "text": format!("TOOL {calls}")})).await;
    assert_eq!(r.turn_end(true).await.0, None);
    let target = r.dir.path().join("root/u.txt");
    assert_eq!(std::fs::read_to_string(&target).unwrap(), "v2");
    assert_eq!(r.call("undo", json!({"session": id})).await["action"], "restored");
    assert_eq!(std::fs::read_to_string(&target).unwrap(), "v1");
    assert_eq!(r.call("undo", json!({"session": id})).await["action"], "removed");
    assert!(!target.exists());
    assert!(r.client().call("undo", json!({"session": id})).await.is_err());

    r.say(&id, "compare me").await;
    let v = r.call("session.get", json!({"session": id})).await;
    let first_reply = v["messages"].as_array().unwrap().last().unwrap()["id"].clone();
    r.call("regenerate", json!({"session": id, "message": first_reply, "profile": "fake2"})).await;
    assert_eq!(r.turn_end(true).await.0, None);
    let v = r.call("session.get", json!({"session": id})).await;
    assert_eq!(v["session"]["profile"], "fake");
    assert_eq!(v["session"]["system_prompt"], "CHAT_SYS");
    assert_eq!(v["session"]["notes"], "MY_NOTE");
    let last = v["messages"].as_array().unwrap().last().unwrap();
    assert_eq!(last["model"], "fake2");
    assert_eq!(v["siblings"][last["id"].as_str().unwrap()], json!([2, 2]));

    let ctx = r.call("context", json!({"session": id})).await;
    assert_eq!(ctx["prompt_source"], "chat override");
    assert_eq!(ctx["ctx"], 32_768);
    assert!(ctx["tools_count"].as_u64().unwrap() > 0);
    assert!(ctx["used"].as_u64().unwrap() > 0);
}

#[tokio::test]
async fn skills_and_personalities_reach_the_model() {
    let mut r = rig(32_768).await;
    let config = r.paths.config.clone();
    std::fs::create_dir_all(config.join("skills/deploy")).unwrap();
    std::fs::write(config.join("skills/deploy/SKILL.md"), "---\nname: deploy\ndescription: Ship a release\n---\nTAG_FIRST").unwrap();
    std::fs::create_dir_all(config.join("personalities")).unwrap();
    std::fs::write(config.join("personalities/pirate.toml"), "prompt = \"SALTY_CAPTAIN\"\n").unwrap();
    let settings = std::fs::read_to_string(config.join("config.toml")).unwrap();
    std::fs::write(config.join("config.toml"), settings.replace("[session]", "[session]\ndefault_personality = \"pirate\"")).unwrap();

    let id = r.session().await;
    let (error, asked) = {
        r.call("send", json!({"session": id, "text": tool("skill", json!({"name": "deploy"}))})).await;
        r.turn_end(false).await
    };
    assert_eq!((error, asked.len()), (None, 0), "loading a skill does not ask");
    assert!(r.last(&id).await.contains("TAG_FIRST"));
    let log = r.dir.path().join("requests.jsonl");
    let first: Value = serde_json::from_str(std::fs::read_to_string(&log).unwrap().lines().next().unwrap()).unwrap();
    assert!(first["messages"][0]["content"].as_str().unwrap().contains("SALTY_CAPTAIN"), "new chats use the default");
    let spec = first["tools"].as_array().unwrap().iter().find(|t| t["function"]["name"] == "skill").unwrap();
    assert!(spec["function"]["description"].as_str().unwrap().contains("deploy: Ship a release"));

    assert!(r.client().call("session.update", json!({"session": id, "personality": "nobody"})).await.is_err());
    r.call("session.update", json!({"session": id, "personality": ""})).await;
    std::fs::remove_file(&log).unwrap();
    assert_eq!(r.say(&id, "plain").await, None);
    assert!(!std::fs::read_to_string(&log).unwrap().contains("SALTY_CAPTAIN"));
}

#[tokio::test]
async fn bulk_delete_removes_target_sessions_and_emits_events() {
    let mut r = rig(32_768).await;
    let s1 = r.session().await;
    let s2 = r.call("session.create", json!({})).await["id"].as_str().unwrap().to_string();
    let s3 = r.call("session.create", json!({})).await["id"].as_str().unwrap().to_string();
    r.say(&s1, "one").await;
    r.say(&s2, "two").await;
    r.say(&s3, "three").await;

    let res = r.call("sessions.delete", json!({"ids": [s1, s2]})).await;
    assert_eq!(res["deleted"], 2);

    let mut deleted = Vec::new();
    while deleted.len() < 2 {
        let e = tokio::time::timeout(Duration::from_secs(5), r.events.recv()).await.expect("timed out").unwrap();
        if let Event::Deleted { session } = e {
            deleted.push(session);
        }
    }
    assert!(deleted.contains(&s1) && deleted.contains(&s2));

    let remaining = r.call("sessions", json!({})).await;
    let ids: Vec<&str> = remaining.as_array().unwrap().iter().filter_map(|s| s["id"].as_str()).collect();
    assert_eq!(ids, [s3.as_str()]);
}

#[tokio::test]
async fn native_rea_hot_cold_pagination_timeout_and_reload() {
    let dir = tempfile::tempdir().unwrap();
    let d = dir.path();
    let paths = Paths { config: d.join("c/lostra"), data: d.join("d/lostra"), runtime: d.join("r/lostra") };
    std::fs::create_dir_all(paths.config.join("profiles")).unwrap();
    std::fs::create_dir_all(d.join("root")).unwrap();
    std::fs::create_dir_all(d.join("r")).unwrap();
    std::fs::write(d.join("fake.ninfer"), "").unwrap();
    let engine = concat!(env!("CARGO_MANIFEST_DIR"), "/tests/fake_engine.py");
    let mcp = concat!(env!("CARGO_MANIFEST_DIR"), "/tests/fake_mcp.py");
    let base_cfg = format!(
        "[session]\ndefault_profile = \"fake\"\n[security]\nunlock = [\"passphrase\"]\n[tools]\nroots = [{:?}]\ntimeout_seconds = 1\n[models]\ndirs = [{d:?}]\n[engines]\nninfer = {engine:?}\n[rea]\nenabled = true\ncommand = {mcp:?}\npermission = \"allow\"\ncatalog = \"hot-cold\"\npack = \"native\"\ntimeout_seconds = 10\n[skills]\ndirs = []\n",
        d.join("root")
    );
    std::fs::write(paths.config.join("config.toml"), &base_cfg).unwrap();
    let profile = "engine = \"ninfer\"\nmodel = \"fake.ninfer\"\nctx = 32768\nvision = true\n[sampling.thinking]\ntemperature = 1.0\n[sampling.direct]\ntemperature = 0.7\n";
    std::fs::write(paths.config.join("profiles/fake.toml"), profile).unwrap();
    let daemon = spawn_env(d, &[("FAKE_MCP_MODE", "rea")]);
    let (client, events) = connect(&paths).await;
    let mut r = Rig { dir, paths, daemon, client: Some(client), events };
    let id = r.session().await;

    // 1. Paginated tools/list loads page 1 and page 2 without cold tools.
    let list = r.call("tools", json!({})).await;
    let names: Vec<&str> = list.as_array().unwrap().iter().filter_map(|t| t["name"].as_str()).collect();
    assert!(names.contains(&"rea__discover_tools"), "{names:?}");
    assert!(names.contains(&"rea__binary_session"), "{names:?}");
    assert!(!names.contains(&"rea__inspect_artifact"), "{names:?}");

    // 2. Single-turn hot/cold discovery refreshes tools via list_changed and returns structuredContent.
    assert_eq!(r.say(&id, &tool("rea__discover_tools", json!({"query": "artifact"}))).await, None);
    let v = r.call("session.get", json!({"session": id})).await;
    let results: Vec<&Value> = v["messages"].as_array().unwrap().iter().filter(|m| m["role"] == "tool").map(|m| &m["parts"][0]).collect();
    assert_eq!(results.len(), 2, "{results:?}");
    assert_eq!(results[1]["ok"], true);
    let inspect_text = results[1]["text"].as_str().unwrap();
    assert!(inspect_text.contains("ELF") && !inspect_text.contains("MISSING_TOOLS"), "{inspect_text}");

    let reqs = std::fs::read_to_string(r.dir.path().join("requests.jsonl")).unwrap();
    assert!(reqs.contains("# Reverse engineering (REA)"), "system prompt missing REA section");
    assert!(reqs.contains("REA test server ready"), "system prompt missing server instructions");

    // 3. Per-server timeout_seconds overrides tools.timeout_seconds = 1.
    assert_eq!(r.say(&id, &tool("rea__slow_op", json!({}))).await, None);
    let v = r.call("session.get", json!({"session": id})).await;
    let last_tool = v["messages"].as_array().unwrap().iter().filter(|m| m["role"] == "tool").map(|m| &m["parts"][0]).next_back().unwrap();
    assert_eq!((&last_tool["ok"], &last_tool["text"]), (&json!(true), &json!("slow ok")));

    // 4. Disabling [rea] live reloads and drops rea__* tools without restarting lostrad.
    std::fs::write(r.paths.config.join("config.toml"), base_cfg.replace("enabled = true", "enabled = false")).unwrap();
    let list_after = r.call("tools", json!({})).await;
    let names_after: Vec<&str> = list_after.as_array().unwrap().iter().filter_map(|t| t["name"].as_str()).collect();
    assert!(!names_after.iter().any(|n| n.starts_with("rea__")), "{names_after:?}");
}
