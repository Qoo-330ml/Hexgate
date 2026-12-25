use std::path::PathBuf;

use tracing_subscriber::EnvFilter;

#[tokio::main]
async fn main() -> anyhow::Result<()> {
    tracing_subscriber::fmt()
        .with_env_filter(
            EnvFilter::try_from_default_env().unwrap_or_else(|_| EnvFilter::new("info")),
        )
        .init();

    let data_dir = std::env::var("HEXGATE_DATA_DIR").unwrap_or_else(|_| "./data".into());
    let config_path = std::env::var("HEXGATE_CONFIG")
        .map(PathBuf::from)
        .unwrap_or_else(|_| PathBuf::from(&data_dir).join("config.yaml"));
    let db_path = std::env::var("HEXGATE_DB")
        .map(PathBuf::from)
        .unwrap_or_else(|_| PathBuf::from(&data_dir).join("hexgate.db"));

    hexgate_server::run_server(config_path, db_path).await
}
