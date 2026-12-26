use serde_json::Value;

/// Compares `vectors` with `tests/fixtures/{name}`, which the Python and Go SDKs also check.
/// `UPDATE_VECTORS=1` rewrites the file.
pub(crate) fn check(name: &str, vectors: &Value) {
    let path = format!("{}/tests/fixtures/{name}", env!("CARGO_MANIFEST_DIR"));
    if std::env::var_os("UPDATE_VECTORS").is_some() {
        std::fs::write(&path, serde_json::to_string_pretty(vectors).unwrap() + "\n").unwrap();
    }
    let stored: Value = serde_json::from_str(&std::fs::read_to_string(&path).unwrap()).unwrap();
    assert_eq!(&stored, vectors);
}
