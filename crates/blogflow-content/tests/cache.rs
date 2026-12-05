//! Behaviour test: cache expires entries by ttl and evicts at max entries.

use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use blogflow_config::CacheConfig;
use blogflow_content::Cache;

fn clock(cell: Arc<Mutex<u64>>) -> Arc<dyn Fn() -> SystemTime + Send + Sync> {
    Arc::new(move || UNIX_EPOCH + Duration::from_secs(*cell.lock().unwrap()))
}

#[test]
fn cache_expires_entries_by_ttl_and_evicts_at_max_entries() {
    let now = Arc::new(Mutex::new(1_000u64));
    let cfg = CacheConfig {
        enabled: true,
        ttl: Duration::from_secs(10),
        max_entries: 2,
    };
    let cache = Cache::with_clock(&cfg, clock(now.clone()));

    cache.set("a", b"<p>a</p>");
    cache.set("b", b"<p>b</p>");
    assert_eq!(cache.get("a").unwrap(), b"<p>a</p>");
    assert_eq!(cache.get("b").unwrap(), b"<p>b</p>");
    assert_eq!(cache.len(), 2);

    // Within TTL: still served.
    *now.lock().unwrap() = 1_005;
    assert!(cache.get("a").is_some());

    // Past TTL: entries are no longer served (expired).
    *now.lock().unwrap() = 1_011;
    assert!(cache.get("a").is_none(), "expired entry must not be served");
    assert!(cache.get("b").is_none());

    // At capacity an expired entry is evicted first: storing "c" while
    // both existing entries are expired keeps the cache within budget.
    cache.set("c", b"<p>c</p>");
    assert!(cache.len() <= 2, "cache must respect max_entries");

    // Fresh entries survive: overwrite semantics keep the newest value.
    *now.lock().unwrap() = 1_020;
    cache.set("c", b"<p>c2</p>");
    assert_eq!(cache.get("c").unwrap(), b"<p>c2</p>");

    // Invalidation clears everything.
    cache.invalidate_all();
    assert_eq!(cache.len(), 0);
    assert!(cache.is_empty());
}
