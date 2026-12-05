//! Behaviour test: watch strategy debounces and filters tracked
//! extensions.

use std::path::PathBuf;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use blogflow_gitops::{is_watched_file, Strategy, WatchStrategy};
use blogflow_otel::Logger;

#[derive(Default)]
struct Counter(Mutex<u64>);

fn reloader(counter: &Arc<Counter>) -> Arc<dyn Fn() -> Result<(), String> + Send + Sync> {
    let c = Arc::clone(counter);
    Arc::new(move || {
        *c.0.lock().unwrap() += 1;
        Ok(())
    })
}

/// watch strategy debounces and filters tracked extensions
#[test]
fn watch_strategy_debounces_and_filters_tracked_extensions() {
    // Extension filter.
    assert!(is_watched_file("posts/hello.md"));
    assert!(is_watched_file("static/css/main.CSS"));
    assert!(is_watched_file("config/site.yaml"));
    assert!(is_watched_file("templates/base.html"));
    assert!(!is_watched_file("posts/hello.txt"));
    assert!(!is_watched_file("posts/draft.md~")); // swap file
    assert!(!is_watched_file(".git/config"));

    let dir = std::env::temp_dir().join(format!("blogflow-watch-test-{}", std::process::id()));
    let _ = std::fs::remove_dir_all(&dir);
    std::fs::create_dir_all(&dir).unwrap();

    let counter = Arc::new(Counter::default());
    let watch = WatchStrategy::new(
        reloader(&counter),
        Arc::new(Logger::new(blogflow_otel::Level::Error)),
    );
    // No dirs configured → start is refused.
    assert!(watch.start().is_err());

    watch.set_dirs(std::slice::from_ref(&dir));
    watch.set_debounce(Duration::from_millis(120));
    watch.start().expect("start");

    // Untracked extension: no reload.
    std::fs::write(dir.join("notes.txt"), b"ignore me").unwrap();
    std::thread::sleep(Duration::from_millis(300));
    assert_eq!(
        *counter.0.lock().unwrap(),
        0,
        "untracked extension must not reload"
    );

    // Two rapid tracked writes coalesce into ONE debounced reload.
    std::fs::write(dir.join("a.md"), b"# A").unwrap();
    std::thread::sleep(Duration::from_millis(20));
    std::fs::write(dir.join("b.md"), b"# B").unwrap();
    std::thread::sleep(Duration::from_millis(600));
    assert_eq!(
        *counter.0.lock().unwrap(),
        1,
        "debounce must coalesce bursts"
    );

    // A later write triggers another reload.
    std::fs::write(dir.join("c.md"), b"# C").unwrap();
    std::thread::sleep(Duration::from_millis(600));
    assert_eq!(*counter.0.lock().unwrap(), 2);

    watch.stop().expect("stop");
    let _ = std::fs::remove_dir_all(&dir);
    let _ = PathBuf::from(&dir);
}
