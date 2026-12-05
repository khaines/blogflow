//! Behaviour test: poll strategy pulls through the injected executor.

use std::sync::{Arc, Mutex};
use std::time::Duration;

use blogflow_gitops::{GitopsError, PollStrategy, PullExecutor, Strategy};
use blogflow_otel::Logger;

/// Fake puller recording every invocation (the Go fake-puller seam).
#[derive(Default)]
struct FakePuller {
    calls: Mutex<Vec<(String, String, String)>>,
    /// Queue of results; when exhausted, defaults to `changed=false`.
    results: Mutex<Vec<bool>>,
}

impl FakePuller {
    fn queue(&self, results: Vec<bool>) {
        *self.results.lock().unwrap() = results;
    }
    fn call_count(&self) -> usize {
        self.calls.lock().unwrap().len()
    }
}

impl PullExecutor for FakePuller {
    fn clone_or_pull(
        &self,
        repo_url: &str,
        branch: &str,
        dest_path: &str,
    ) -> Result<bool, GitopsError> {
        self.calls
            .lock()
            .unwrap()
            .push((repo_url.into(), branch.into(), dest_path.into()));
        let mut results = self.results.lock().unwrap();
        Ok(if results.is_empty() {
            false
        } else {
            results.remove(0)
        })
    }
}

#[derive(Default)]
struct Counter(Mutex<u64>);

fn reloader(counter: &Arc<Counter>) -> Arc<dyn Fn() -> Result<(), String> + Send + Sync> {
    let c = Arc::clone(counter);
    Arc::new(move || {
        *c.0.lock().unwrap() += 1;
        Ok(())
    })
}

#[test]
fn poll_strategy_pulls_through_the_injected_executor() {
    let counter = Arc::new(Counter::default());
    let fake = Arc::new(FakePuller::default());
    fake.queue(vec![true, true, false]);

    // Test seam: sub-second interval without the 30s guard.
    let poll = PollStrategy::new_for_test(
        Duration::from_millis(40),
        reloader(&counter),
        Arc::new(Logger::new(blogflow_otel::Level::Error)),
    );

    // Start without a puller is refused.
    assert!(poll.start().is_err());

    // Wire the executor and repo details.
    poll.set_puller(
        Arc::new(FakePullerProxy(Arc::clone(&fake))),
        "https://example.com/content.git",
        "main",
        "/data/content",
    );
    poll.start().expect("start");
    // Double start is refused.
    assert!(poll.start().is_err());

    // Let a few ticks run, then stop.
    std::thread::sleep(Duration::from_millis(300));
    poll.stop().expect("stop");

    let calls = fake.calls.lock().unwrap().clone();
    assert!(
        calls.len() >= 2,
        "executor must be pulled repeatedly: {}",
        calls.len()
    );
    for (repo, branch, dest) in &calls {
        assert_eq!(repo, "https://example.com/content.git");
        assert_eq!(branch, "main");
        assert_eq!(dest, "/data/content");
    }
    // Reload fires only for changed pulls (two `true`s queued).
    assert_eq!(*counter.0.lock().unwrap(), 2);

    // After stop, no further pulls happen.
    let before = fake.call_count();
    std::thread::sleep(Duration::from_millis(150));
    assert_eq!(fake.call_count(), before, "stopped strategy must not pull");
}

/// Bridges a shared fake through the `Arc<dyn PullExecutor>` seam.
struct FakePullerProxy(Arc<FakePuller>);
impl PullExecutor for FakePullerProxy {
    fn clone_or_pull(
        &self,
        repo_url: &str,
        branch: &str,
        dest_path: &str,
    ) -> Result<bool, GitopsError> {
        self.0.clone_or_pull(repo_url, branch, dest_path)
    }
}
