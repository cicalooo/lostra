#[tokio::main]
async fn main() -> anyhow::Result<()> {
    lostra::daemon::serve(lostra::config::Paths::from_env()?).await
}
