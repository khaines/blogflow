//! blogflow CLI entry point: subcommands `healthcheck` and `version` run
//! before flag parsing; the default mode serves the site.

use std::future::IntoFuture;
use std::sync::Arc;

fn main() {
    let args: Vec<String> = std::env::args().skip(1).collect();

    // Subcommands that must run before flag parsing.
    if let Some(first) = args.first() {
        match first.as_str() {
            "healthcheck" => {
                std::process::exit(blogflow_cli::healthcheck::run(&args[1..]));
            }
            "version" => {
                println!("{}", blogflow_cli::version::version_string());
                std::process::exit(0);
            }
            _ => {}
        }
    }

    // Parse flags.
    let flags = match blogflow_cli::app::parse_flags(&args) {
        Ok(f) => f,
        Err(e) => {
            eprintln!("blogflow: {e}");
            std::process::exit(2);
        }
    };

    if args.iter().any(|a| a == "--version" || a == "-version") {
        println!("{}", blogflow_cli::version::version_string());
        std::process::exit(0);
    }

    // OTel init (opt-in via OTEL_* env vars).
    let _otel = match blogflow_otel::init::init("blogflow", blogflow_cli::version::VERSION) {
        Ok((init, shutdown)) => Some((init, shutdown)),
        Err(e) => {
            eprintln!("otel init error: {e}");
            std::process::exit(1);
        }
    };

    // Build the app.
    let app = match blogflow_cli::app::build_app(&flags) {
        Ok(app) => app,
        Err(e) => {
            eprintln!("blogflow: {e}");
            std::process::exit(1);
        }
    };

    // Start the sync strategy (non-fatal).
    let sync_started = app.strategy.start().is_ok();
    if !sync_started {
        app.logger.warn(
            "sync strategy disabled — content will not auto-reload",
            &[(
                "strategy",
                blogflow_otel::Field::Str(app.strategy.name().to_string()),
            )],
        );
    } else {
        app.logger.info(
            "sync strategy started",
            &[(
                "strategy",
                blogflow_otel::Field::Str(app.strategy.name().to_string()),
            )],
        );
    }

    // Build routers.
    let (public, ops) = blogflow_cli::app::build_routers(&app);

    // Start the servers.
    let rt = match tokio::runtime::Runtime::new() {
        Ok(rt) => rt,
        Err(e) => {
            eprintln!("blogflow: failed to create runtime: {e}");
            std::process::exit(1);
        }
    };

    let port = app.cfg.server.port;
    let ops_port = if app.cfg.server.ops_port > 0 {
        app.cfg.server.ops_port
    } else {
        app.cfg.server.metrics_port
    };

    let public_addr = format!("0.0.0.0:{port}");
    let ops_addr = format!("0.0.0.0:{ops_port}");

    let shutdown = tokio::signal::ctrl_c();

    rt.block_on(async {
        let public_listener = match tokio::net::TcpListener::bind(&public_addr).await {
            Ok(l) => l,
            Err(e) => {
                eprintln!("blogflow: failed to bind {public_addr}: {e}");
                std::process::exit(1);
            }
        };
        app.logger.info(
            "server ready",
            &[("addr", blogflow_otel::Field::Str(public_addr.clone()))],
        );

        let go_tasks = Arc::clone(&app.go_tasks);
        let mut tasks = vec![tokio::spawn(async move {
            let _guard = go_tasks.track();
            axum::serve(public_listener, public).into_future().await
        })];
        if ops_port > 0 {
            match tokio::net::TcpListener::bind(&ops_addr).await {
                Ok(l) => {
                    let go_tasks = Arc::clone(&app.go_tasks);
                    tasks.push(tokio::spawn(async move {
                        let _guard = go_tasks.track();
                        axum::serve(l, ops.expect("ops router")).into_future().await
                    }));
                    app.logger.info(
                        "ops server ready",
                        &[("addr", blogflow_otel::Field::Str(ops_addr.clone()))],
                    );
                }
                Err(e) => {
                    eprintln!("blogflow: failed to bind ops {ops_addr}: {e}");
                }
            }
        }

        // Wait for the shutdown signal or for the public server to error.
        tokio::select! {
            _ = shutdown => {
                app.logger.info("shutdown signal received", &[]);
            }
            res = &mut tasks[0] => {
                match res {
                    Ok(Ok(())) => {}
                    Ok(Err(e)) => eprintln!("server error: {e}"),
                    Err(e) => eprintln!("server task failed: {e}"),
                }
            }
        }
        for t in tasks {
            t.abort();
        }
    });

    app.logger.info("server stopped", &[]);
}
