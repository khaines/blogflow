//! Hand-rolled Prometheus-style metrics registry with a text-exposition
//! encoder.
//!
//! Replaces `prometheus/client_golang` from the Go implementation. It
//! reproduces the exposition shape (HELP/TYPE lines, sample naming, label
//! escaping, histogram `_bucket`/`_sum`/`_count` samples, families sorted by
//! name) closely enough that the existing `/metrics` golden fixtures and the
//! `examples/grafana/` dashboards render unmodified.

use std::collections::BTreeMap;
use std::fmt::Write as _;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};

/// A label set: label name → label value (kept sorted for deterministic
/// exposition).
pub type Labels = BTreeMap<String, String>;

/// f64 stored in an [`AtomicU64`] via bit-cast, so gauges/counters/histograms
/// can be updated lock-free.
#[derive(Debug)]
struct AtomicF64(AtomicU64);

impl AtomicF64 {
    const fn new(v: f64) -> Self {
        Self(AtomicU64::new(v.to_bits()))
    }
    fn load(&self) -> f64 {
        f64::from_bits(self.0.load(Ordering::Relaxed))
    }
    fn store(&self, v: f64) {
        self.0.store(v.to_bits(), Ordering::Relaxed);
    }
    fn add(&self, delta: f64) {
        let mut cur = self.0.load(Ordering::Relaxed);
        loop {
            let next = (f64::from_bits(cur) + delta).to_bits();
            match self
                .0
                .compare_exchange_weak(cur, next, Ordering::Relaxed, Ordering::Relaxed)
            {
                Ok(_) => return,
                Err(observed) => cur = observed,
            }
        }
    }
}

/// One exposition sample: metric-name override (histogram `_sum`/`_count`
/// suffixes), label set, value.
struct Sample {
    name: Option<String>,
    labels: Labels,
    value: f64,
}

enum FamilyKind {
    Counter,
    Gauge,
    Histogram,
    Custom(&'static str),
}

/// One registered metric family plus a collector closure producing its
/// samples at exposition time.
struct Family {
    name: String,
    help: String,
    kind: FamilyKind,
    collect: Box<dyn Fn() -> Vec<Sample> + Send + Sync>,
}

/// A Prometheus-style metrics registry.
///
/// Metric families are registered with a name, HELP text, kind and label
/// names, and updated through the handles ([`Counter`], [`Gauge`],
/// [`Histogram`] and their `*Vec` forms) returned by the registration calls.
/// [`Registry::render`] produces the text exposition.
#[derive(Default)]
pub struct Registry {
    families: Mutex<Vec<Arc<Family>>>,
}

impl Registry {
    /// Creates an empty registry.
    pub fn new() -> Self {
        Self::default()
    }

    /// Registers a counter family. `labels` are the label names (in order);
    /// they must be supplied when obtaining per-label-set counters via
    /// [`CounterVec::with_label_values`].
    pub fn counter(&self, name: &str, help: &str, _labels: &[&str]) -> CounterVec {
        let vec = Arc::new(LabeledShards {
            shards: Mutex::new(BTreeMap::new()),
        });
        let collect_shards = Arc::clone(&vec);
        let name = name.to_string();
        let help = help.to_string();
        self.register(
            name,
            help,
            FamilyKind::Counter,
            Box::new(move || {
                let shards = collect_shards
                    .shards
                    .lock()
                    .expect("counter registry poisoned");
                shards
                    .iter()
                    .map(|(labels, c)| Sample {
                        name: None,
                        labels: labels.clone(),
                        value: c.load() as f64,
                    })
                    .collect()
            }),
        );
        CounterVec { inner: vec }
    }

    /// Registers a gauge family.
    pub fn gauge(&self, name: &str, help: &str, _labels: &[&str]) -> GaugeVec {
        let vec = Arc::new(LabeledShards {
            shards: Mutex::new(BTreeMap::new()),
        });
        let collect_shards = Arc::clone(&vec);
        let name = name.to_string();
        let help = help.to_string();
        self.register(
            name,
            help,
            FamilyKind::Gauge,
            Box::new(move || {
                let shards = collect_shards
                    .shards
                    .lock()
                    .expect("gauge registry poisoned");
                shards
                    .iter()
                    .map(|(labels, g)| Sample {
                        name: None,
                        labels: labels.clone(),
                        value: g.load(),
                    })
                    .collect()
            }),
        );
        GaugeVec { inner: vec }
    }

    /// Registers an unnamed (no label dimensions) gauge whose value is
    /// computed at exposition time (the equivalent of
    /// `prometheus.NewGaugeFunc`).
    pub fn gauge_fn<F>(&self, name: &str, help: &str, f: F)
    where
        F: Fn() -> f64 + Send + Sync + 'static,
    {
        let name = name.to_string();
        let help = help.to_string();
        self.register(
            name,
            help,
            FamilyKind::Gauge,
            Box::new(move || {
                vec![Sample {
                    name: None,
                    labels: Labels::new(),
                    value: f(),
                }]
            }),
        );
    }

    /// Registers an unnamed (no label dimensions) counter.
    pub fn counter_simple(&self, name: &str, help: &str) -> Counter {
        let cell = Arc::new(AtomicF64::new(0.0));
        let collect_cell = Arc::clone(&cell);
        let name = name.to_string();
        let help = help.to_string();
        self.register(
            name,
            help,
            FamilyKind::Counter,
            Box::new(move || {
                vec![Sample {
                    name: None,
                    labels: Labels::new(),
                    value: collect_cell.load() as f64,
                }]
            }),
        );
        Counter(cell)
    }

    /// Registers an unnamed (no label dimensions) gauge (the equivalent of
    /// `prometheus.NewGauge`).
    pub fn gauge_simple(&self, name: &str, help: &str) -> Gauge {
        let cell = Arc::new(AtomicF64::new(0.0));
        let collect_cell = Arc::clone(&cell);
        let name = name.to_string();
        let help = help.to_string();
        self.register(
            name,
            help,
            FamilyKind::Gauge,
            Box::new(move || {
                vec![Sample {
                    name: None,
                    labels: Labels::new(),
                    value: collect_cell.load(),
                }]
            }),
        );
        Gauge(cell)
    }

    /// Registers a histogram family with the given bucket upper bounds
    /// (sorted internally; `+Inf` is implicit).
    pub fn histogram(
        &self,
        name: &str,
        help: &str,
        buckets: &[f64],
        _labels: &[&str],
    ) -> HistogramVec {
        let mut bounds: Vec<f64> = buckets.to_vec();
        bounds.sort_by(|a, b| a.partial_cmp(b).unwrap_or(std::cmp::Ordering::Equal));
        let vec = Arc::new(HistogramShards {
            name: name.to_string(),
            bounds: Arc::new(bounds),
            shards: Mutex::new(BTreeMap::new()),
        });
        let collect_shards = Arc::clone(&vec);
        let name = name.to_string();
        let help = help.to_string();
        self.register(
            name,
            help,
            FamilyKind::Histogram,
            Box::new(move || {
                let shards = collect_shards
                    .shards
                    .lock()
                    .expect("histogram registry poisoned");
                let mut out = Vec::new();
                for (labels, h) in shards.iter() {
                    for (i, bound) in collect_shards.bounds.iter().enumerate() {
                        let mut blabels = labels.clone();
                        blabels.insert("le".to_string(), format_f64_go(*bound));
                        out.push(Sample {
                            name: Some(format!("{}_bucket", collect_shards.name)),
                            labels: blabels,
                            value: h.counts[i].load(Ordering::Relaxed) as f64,
                        });
                    }
                    let mut blabels = labels.clone();
                    blabels.insert("le".to_string(), "+Inf".to_string());
                    out.push(Sample {
                        name: Some(format!("{}_bucket", collect_shards.name)),
                        labels: blabels,
                        value: h.count.load(Ordering::Relaxed) as f64,
                    });
                    out.push(Sample {
                        name: Some(format!("{}_sum", collect_shards.name)),
                        labels: labels.clone(),
                        value: h.sum.load(),
                    });
                    out.push(Sample {
                        name: Some(format!("{}_count", collect_shards.name)),
                        labels: labels.clone(),
                        value: h.count.load(Ordering::Relaxed) as f64,
                    });
                }
                out
            }),
        );
        HistogramVec {
            inner: Arc::clone(&vec),
        }
    }

    /// Registers a custom family whose samples (names, labels, values) are
    /// produced by the given closure at exposition time. `type_name` is the
    /// literal `# TYPE` value (e.g. `summary`).
    pub fn register_custom<F>(&self, name: &str, help: &str, type_name: &'static str, f: F)
    where
        F: Fn() -> Vec<CustomSample> + Send + Sync + 'static,
    {
        let name = name.to_string();
        let help = help.to_string();
        self.register(
            name,
            help,
            FamilyKind::Custom(type_name),
            Box::new(move || {
                f().into_iter()
                    .map(|s| Sample {
                        name: s.name,
                        labels: s.labels,
                        value: s.value,
                    })
                    .collect()
            }),
        );
    }

    fn register(
        &self,
        name: String,
        help: String,
        kind: FamilyKind,
        collect: Box<dyn Fn() -> Vec<Sample> + Send + Sync>,
    ) {
        self.families
            .lock()
            .expect("registry poisoned")
            .push(Arc::new(Family {
                name,
                help,
                kind,
                collect,
            }));
    }

    /// Renders the registry in the Prometheus text exposition format.
    ///
    /// Families are sorted by name; samples within a family are sorted by
    /// their full metric name and label list, matching the Go
    /// `promhttp.Handler()` exposition shape.
    pub fn render(&self) -> String {
        let families: Vec<Arc<Family>> = {
            let guard = self.families.lock().expect("registry poisoned");
            let mut v = guard.clone();
            v.sort_by(|a, b| a.name.cmp(&b.name));
            v
        };

        let mut out = String::new();
        for family in families {
            let mut samples = (family.collect)();
            samples.sort_by(|a, b| {
                let na = a.name.clone().unwrap_or_else(|| family.name.clone());
                let nb = b.name.clone().unwrap_or_else(|| family.name.clone());
                (na, format_labels(&a.labels)).cmp(&(nb, format_labels(&b.labels)))
            });
            let type_name = match family.kind {
                FamilyKind::Counter => "counter",
                FamilyKind::Gauge => "gauge",
                FamilyKind::Histogram => "histogram",
                FamilyKind::Custom(t) => t,
            };
            let _ = writeln!(
                out,
                "# HELP {} {}",
                family.name,
                family.help.replace('\\', "\\\\").replace('\n', "\\n")
            );
            let _ = writeln!(out, "# TYPE {} {}", family.name, type_name);
            for sample in samples {
                let base = sample.name.unwrap_or_else(|| family.name.clone());
                let mut line = base;
                if !sample.labels.is_empty() {
                    line.push('{');
                    let mut first = true;
                    for (k, v) in &sample.labels {
                        if !first {
                            line.push(',');
                        }
                        first = false;
                        let _ = write!(line, "{}=\"{}\"", k, escape_label_value(v));
                    }
                    line.push('}');
                }
                let _ = write!(line, " {}\n", format_f64_go(sample.value));
                out.push_str(&line);
            }
        }
        out
    }
}

/// A custom sample produced by [`Registry::register_custom`].
pub struct CustomSample {
    /// Metric-name override (e.g. `x_bucket`); `None` uses the family name.
    pub name: Option<String>,
    /// Label set.
    pub labels: Labels,
    /// Sample value.
    pub value: f64,
}

fn format_labels(labels: &Labels) -> String {
    let mut s = String::new();
    for (k, v) in labels {
        let _ = write!(s, "{}=\"{}\",", k, v);
    }
    s
}

fn escape_label_value(v: &str) -> String {
    let mut out = String::with_capacity(v.len());
    for c in v.chars() {
        match c {
            '\\' => out.push_str("\\\\"),
            '"' => out.push_str("\\\""),
            '\n' => out.push_str("\\n"),
            _ => out.push(c),
        }
    }
    out
}

/// Formats a float the way Go's `strconv.FormatFloat(v, 'g', -1, 64)` does,
/// which is what `promhttp` uses for sample values and `le` bucket labels.
pub fn format_f64_go_public(v: f64) -> String {
    format_f64_go(v)
}

pub(crate) fn format_f64_go(v: f64) -> String {
    if v.is_nan() {
        return "NaN".to_string();
    }
    if v.is_infinite() {
        return if v > 0.0 {
            "+Inf".to_string()
        } else {
            "-Inf".to_string()
        };
    }
    if v == 0.0 {
        return "0".to_string();
    }
    // Exponent from the shortest scientific representation.
    let sci = format!("{:e}", v);
    let exp: i32 = sci
        .split('e')
        .nth(1)
        .and_then(|e| e.parse().ok())
        .unwrap_or(0);
    if exp < -4 || exp >= 21 {
        // Exponential form with at least two exponent digits and explicit sign.
        let (mantissa, _) = sci.split_once('e').unwrap_or((sci.as_str(), "0"));
        let mantissa = mantissa.trim_end_matches('.');
        let sign = if exp < 0 { '-' } else { '+' };
        format!("{}e{}{:02}", mantissa, sign, exp.abs())
    } else {
        format!("{}", v)
    }
}

// ---------------------------------------------------------------------------
// Handles
// ---------------------------------------------------------------------------

/// A counter without label dimensions.
#[derive(Clone)]
pub struct Counter(Arc<AtomicF64>);

impl Counter {
    /// Adds one to the counter.
    pub fn inc(&self) {
        self.0.add(1.0);
    }
    /// Adds `delta` to the counter.
    pub fn add(&self, delta: f64) {
        self.0.add(delta);
    }
}

struct LabeledShards {
    shards: Mutex<BTreeMap<Labels, Arc<AtomicF64>>>,
}

/// A counter family with label dimensions.
#[derive(Clone)]
pub struct CounterVec {
    inner: Arc<LabeledShards>,
}

impl CounterVec {
    /// Returns the counter for the given label values, creating the series
    /// on first use (the `WithLabelValues` equivalent; calling it for every
    /// outcome pre-creates the zero-valued series at startup).
    pub fn with_label_values(&self, values: &[(&str, &str)]) -> Counter {
        let mut labels = Labels::new();
        for (name, value) in values {
            labels.insert((*name).to_string(), (*value).to_string());
        }
        let mut shards = self.inner.shards.lock().expect("counter vec poisoned");
        let entry = shards
            .entry(labels)
            .or_insert_with(|| Arc::new(AtomicF64::new(0.0)));
        Counter(Arc::clone(entry))
    }
}

/// A gauge family with label dimensions.
#[derive(Clone)]
pub struct GaugeVec {
    inner: Arc<LabeledShards>,
}

impl GaugeVec {
    /// Returns the gauge for the given label values, creating the series on
    /// first use.
    pub fn with_label_values(&self, values: &[(&str, &str)]) -> Gauge {
        let mut labels = Labels::new();
        for (name, value) in values {
            labels.insert((*name).to_string(), (*value).to_string());
        }
        let mut shards = self.inner.shards.lock().expect("gauge vec poisoned");
        let entry = shards
            .entry(labels)
            .or_insert_with(|| Arc::new(AtomicF64::new(0.0)));
        Gauge(Arc::clone(entry))
    }
}

/// A gauge without label dimensions.
#[derive(Clone)]
pub struct Gauge(Arc<AtomicF64>);

impl Gauge {
    /// Sets the gauge to `v`.
    pub fn set(&self, v: f64) {
        self.0.store(v);
    }
    /// Adds one to the gauge.
    pub fn inc(&self) {
        self.0.add(1.0);
    }
    /// Subtracts one from the gauge.
    pub fn dec(&self) {
        self.0.add(-1.0);
    }
}

/// A callback-backed gauge type marker (exposition gauges are registered
/// with [`Registry::gauge_fn`]).
pub enum GaugeFn {}

struct HistogramShards {
    name: String,
    bounds: Arc<Vec<f64>>,
    shards: Mutex<BTreeMap<Labels, Arc<HistogramState>>>,
}

struct HistogramState {
    counts: Vec<AtomicU64>,
    count: AtomicU64,
    sum: AtomicF64,
}

/// A histogram family with label dimensions.
#[derive(Clone)]
pub struct HistogramVec {
    inner: Arc<HistogramShards>,
}

impl HistogramVec {
    /// Returns the histogram for the given label values, creating the series
    /// on first use.
    pub fn with_label_values(&self, values: &[(&str, &str)]) -> Histogram {
        let mut labels = Labels::new();
        for (name, value) in values {
            labels.insert((*name).to_string(), (*value).to_string());
        }
        let mut shards = self.inner.shards.lock().expect("histogram vec poisoned");
        let entry = shards.entry(labels).or_insert_with(|| {
            Arc::new(HistogramState {
                counts: (0..self.inner.bounds.len())
                    .map(|_| AtomicU64::new(0))
                    .collect(),
                count: AtomicU64::new(0),
                sum: AtomicF64::new(0.0),
            })
        });
        Histogram {
            bounds: Arc::clone(&self.inner.bounds),
            state: Arc::clone(entry),
        }
    }
}

/// A histogram without label dimensions.
#[derive(Clone)]
pub struct Histogram {
    bounds: Arc<Vec<f64>>,
    state: Arc<HistogramState>,
}

impl Histogram {
    /// Records one observation of `v`.
    pub fn observe(&self, v: f64) {
        for (i, bound) in self.bounds.iter().enumerate() {
            if v <= *bound {
                self.state.counts[i].fetch_add(1, Ordering::Relaxed);
            }
        }
        self.state.sum.add(v);
        self.state.count.fetch_add(1, Ordering::Relaxed);
    }
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_format_f64_go_matches_go_g_format() {
        assert_eq!(format_f64_go(0.0), "0");
        assert_eq!(format_f64_go(1.0), "1");
        assert_eq!(format_f64_go(0.0005), "0.0005");
        assert_eq!(format_f64_go(1e-5), "1e-05");
        assert_eq!(format_f64_go(5e-5), "5e-05");
        assert_eq!(format_f64_go(0.1), "0.1");
        assert_eq!(format_f64_go(2.5), "2.5");
        assert_eq!(format_f64_go(f64::INFINITY), "+Inf");
        assert_eq!(format_f64_go(1e21), "1e+21");
    }

    #[test]
    fn test_counter_exposition_with_labels() {
        let reg = Registry::new();
        let c = reg.counter(
            "blogflow_webhook_requests_total",
            "Webhook requests by outcome.",
            &["outcome"],
        );
        for outcome in ["ok", "forbidden_ip"] {
            c.with_label_values(&[("outcome", outcome)]).inc();
        }
        let out = reg.render();
        assert!(
            out.contains("# HELP blogflow_webhook_requests_total Webhook requests by outcome.\n")
        );
        assert!(out.contains("# TYPE blogflow_webhook_requests_total counter\n"));
        assert!(out.contains("blogflow_webhook_requests_total{outcome=\"forbidden_ip\"} 1\n"));
        assert!(out.contains("blogflow_webhook_requests_total{outcome=\"ok\"} 1\n"));
    }

    #[test]
    fn test_histogram_exposition_shape() {
        let reg = Registry::new();
        let h = reg.histogram(
            "blogflow_http_request_duration_seconds",
            "Duration of HTTP requests in seconds.",
            &[
                0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0,
            ],
            &["method", "path", "status"],
        );
        h.with_label_values(&[("method", "GET"), ("path", "/{$}"), ("status", "2xx")])
            .observe(0.0008);
        let out = reg.render();
        assert!(out.contains("# TYPE blogflow_http_request_duration_seconds histogram\n"));
        assert!(out.contains(
            "blogflow_http_request_duration_seconds_bucket{le=\"0.001\",method=\"GET\",path=\"/{$}\",status=\"2xx\"} 1\n"
        ));
        assert!(out.contains(
            "blogflow_http_request_duration_seconds_bucket{le=\"+Inf\",method=\"GET\",path=\"/{$}\",status=\"2xx\"} 1\n"
        ));
        assert!(out.contains(
            "blogflow_http_request_duration_seconds_sum{method=\"GET\",path=\"/{$}\",status=\"2xx\"} 0.0008\n"
        ));
        assert!(out.contains(
            "blogflow_http_request_duration_seconds_count{method=\"GET\",path=\"/{$}\",status=\"2xx\"} 1\n"
        ));
    }

    #[test]
    fn test_families_sorted_by_name() {
        let reg = Registry::new();
        reg.counter("zeta_total", "z", &[]);
        reg.counter("alpha_total", "a", &[]);
        let out = reg.render();
        let alpha = out.find("alpha_total").expect("alpha");
        let zeta = out.find("zeta_total").expect("zeta");
        assert!(alpha < zeta);
    }

    #[test]
    fn test_gauge_fn_and_simple_counter() {
        let reg = Registry::new();
        let c = reg.counter_simple("blogflow_http_requests_in_flight", "in flight");
        let size = std::sync::atomic::AtomicUsize::new(7);
        reg.gauge_fn("blogflow_overlay_negcache_size", "negcache", move || {
            size.load(Ordering::Relaxed) as f64
        });
        c.inc();
        let out = reg.render();
        assert!(out.contains("blogflow_http_requests_in_flight 1\n"));
        assert!(out.contains("blogflow_overlay_negcache_size 7\n"));
    }
}
