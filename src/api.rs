//! HTTP API. One mutex serializes writers, which keeps the ledger strictly consistent.
use crate::fx::SCALE;
use crate::intel::outliers;
use crate::ledger::{AccountId, Currency, Error};
use crate::lending::{schedule, Loan};
use crate::recon::{reconcile, StatementLine};
use axum::extract::{Path, Query, Request, State};
use axum::http::{Method, StatusCode};
use axum::middleware::Next;
use axum::response::{IntoResponse, Response};
use axum::routing::{get, post};
use axum::{Json, Router};
use serde::Deserialize;
use serde_json::{json, Value};
use std::sync::Arc;

use crate::engine::Engine;

struct ApiErr(Error);
type R = Result<Json<Value>, ApiErr>;

impl From<Error> for ApiErr {
    fn from(e: Error) -> Self {
        ApiErr(e)
    }
}
impl IntoResponse for ApiErr {
    fn into_response(self) -> Response {
        let code = match &self.0 {
            Error::IdempotencyConflict => StatusCode::CONFLICT,
            Error::UnknownAccount(_) => StatusCode::NOT_FOUND,
            Error::Io(_) | Error::Overflow => StatusCode::INTERNAL_SERVER_ERROR,
            _ => StatusCode::UNPROCESSABLE_ENTITY,
        };
        (code, Json(json!({ "error": self.0.to_string() }))).into_response()
    }
}

fn ccy(s: &str) -> Result<Currency, ApiErr> {
    Currency::parse(s).ok_or_else(|| ApiErr(Error::BadRequest(format!("bad currency: {s}"))))
}

#[derive(Deserialize)]
struct NewAcct { name: String, currency: Option<String> }
#[derive(Deserialize)]
struct Move { account: u64, amount: i64, key: String }
#[derive(Deserialize)]
struct Xfer { from: u64, to: u64, amount: i64, #[serde(default)] fee: i64, key: String }
#[derive(Deserialize)]
struct Rate { from: String, to: String, rate: f64 }
#[derive(Deserialize)]
struct Conv { from: u64, to: u64, amount: i64, key: String }
#[derive(Deserialize)]
struct Disburse { account: u64, loan: Loan, key: String }
#[derive(Deserialize)]
struct Repay { account: u64, loan: Loan, n: usize, key: String }
#[derive(Deserialize)]
struct Recon { lines: Vec<StatementLine> }
#[derive(Deserialize)]
struct Th { threshold: Option<f64> }

async fn new_acct(State(e): State<Engine>, Json(b): Json<NewAcct>) -> R {
    let c = ccy(b.currency.as_deref().unwrap_or("USD"))?;
    let id = e.run(move |p| p.open_customer_in(&b.name, c)).await?;
    Ok(Json(json!({ "id": id.0 })))
}
async fn balance(State(e): State<Engine>, Path(id): Path<u64>) -> R {
    let (bal, c) = e
        .run(move |p| {
            let id = AccountId(id);
            let bal = p.ledger.balance(id).ok_or(Error::UnknownAccount(id))?;
            Ok((bal, p.ledger.currency(id).map(|c| c.code())))
        })
        .await?;
    Ok(Json(json!({ "id": id, "balance": bal, "currency": c })))
}
async fn deposit(State(e): State<Engine>, Json(b): Json<Move>) -> R {
    Ok(Json(json!({ "txn": e.run(move |p| p.deposit(AccountId(b.account), b.amount, &b.key)).await? })))
}
async fn withdraw(State(e): State<Engine>, Json(b): Json<Move>) -> R {
    Ok(Json(json!({ "txn": e.run(move |p| p.withdraw(AccountId(b.account), b.amount, &b.key)).await? })))
}
async fn transfer(State(e): State<Engine>, Json(b): Json<Xfer>) -> R {
    let t = e.run(move |p| p.transfer(AccountId(b.from), AccountId(b.to), b.amount, b.fee, &b.key)).await?;
    Ok(Json(json!({ "txn": t })))
}
async fn set_rate(State(e): State<Engine>, Json(b): Json<Rate>) -> R {
    if !b.rate.is_finite() {
        return Err(ApiErr(Error::BadRequest("rate must be finite".into())));
    }
    let (f, t, r) = (ccy(&b.from)?, ccy(&b.to)?, (b.rate * SCALE as f64).round() as i128);
    e.run(move |p| p.set_rate(f, t, r)).await?;
    Ok(Json(json!({ "ok": true })))
}
async fn convert(State(e): State<Engine>, Json(b): Json<Conv>) -> R {
    let (txn, received) = e.run(move |p| p.convert(AccountId(b.from), AccountId(b.to), b.amount, &b.key)).await?;
    Ok(Json(json!({ "txn": txn, "received": received })))
}
async fn sched(Json(l): Json<Loan>) -> R {
    Ok(Json(json!({ "installments": schedule(&l) })))
}
async fn disburse(State(e): State<Engine>, Json(b): Json<Disburse>) -> R {
    let t = e.run(move |p| p.disburse(AccountId(b.account), b.loan.principal, &b.key)).await?;
    Ok(Json(json!({ "txn": t })))
}
async fn repay(State(e): State<Engine>, Json(b): Json<Repay>) -> R {
    let inst = b.n.checked_sub(1).and_then(|k| schedule(&b.loan).get(k).cloned()).ok_or_else(|| ApiErr(Error::BadRequest("no such installment".into())))?;
    Ok(Json(json!({ "txn": e.run(move |p| p.repay(AccountId(b.account), &inst, &b.key)).await? })))
}
async fn recon(State(e): State<Engine>, Json(b): Json<Recon>) -> R {
    let v = e.run(move |p| Ok(serde_json::to_value(reconcile(&p.ledger, &b.lines)).unwrap_or(Value::Null))).await?;
    Ok(Json(v))
}
async fn anomalies(State(e): State<Engine>, Path(id): Path<u64>, Query(q): Query<Th>) -> R {
    let th = q.threshold.unwrap_or(3.5);
    let flagged = e
        .run(move |p| {
            let amts = p.ledger.account_amounts(AccountId(id));
            Ok(outliers(&amts, th).into_iter().map(|i| json!({ "index": i, "amount": amts[i] })).collect::<Vec<Value>>())
        })
        .await?;
    Ok(Json(json!({ "flagged": flagged })))
}
async fn trial(State(e): State<Engine>) -> R {
    Ok(Json(json!({ "trial_balance": e.run(|p| Ok(p.ledger.trial_balance())).await? })))
}
async fn snapshot(State(e): State<Engine>) -> R {
    Ok(Json(json!({ "journal_offset": e.run(|p| p.snapshot()).await? })))
}
async fn stats(State(e): State<Engine>) -> R {
    let (jobs, batches) = e.stats();
    Ok(Json(json!({ "jobs": jobs, "fsync_batches": batches })))
}

/// Bearer-token auth. Keys marked read-only may only issue GET requests.
#[derive(Clone)]
pub struct Auth {
    /// (key, read_only)
    pub keys: Arc<Vec<(String, bool)>>,
    pub open: bool,
}

fn ct_eq(a: &[u8], b: &[u8]) -> bool {
    a.len() == b.len() && a.iter().zip(b).fold(0u8, |acc, (x, y)| acc | (x ^ y)) == 0
}

async fn guard(State(a): State<Auth>, req: Request, next: Next) -> Response {
    if a.open || req.uri().path() == "/health" {
        return next.run(req).await;
    }
    let tok = req.headers().get("authorization").and_then(|v| v.to_str().ok()).and_then(|v| v.strip_prefix("Bearer "));
    let mut found = None;
    if let Some(t) = tok {
        for (k, ro) in a.keys.iter() {
            if ct_eq(k.as_bytes(), t.as_bytes()) {
                found = Some(*ro);
            }
        }
    }
    match found {
        None => (StatusCode::UNAUTHORIZED, Json(json!({ "error": "missing or invalid API key" }))).into_response(),
        Some(true) if req.method() != Method::GET => (StatusCode::FORBIDDEN, Json(json!({ "error": "read-only key" }))).into_response(),
        _ => next.run(req).await,
    }
}

pub fn router(s: Engine, auth: Auth) -> Router {
    Router::new()
        .route("/health", get(|| async { "ok" }))
        .route("/trial", get(trial))
        .route("/admin/stats", get(stats))
        .route("/admin/snapshot", post(snapshot))
        .route("/accounts", post(new_acct))
        .route("/accounts/:id", get(balance))
        .route("/accounts/:id/anomalies", get(anomalies))
        .route("/deposit", post(deposit))
        .route("/withdraw", post(withdraw))
        .route("/transfer", post(transfer))
        .route("/fx/rates", post(set_rate))
        .route("/fx/convert", post(convert))
        .route("/loans/schedule", post(sched))
        .route("/loans/disburse", post(disburse))
        .route("/loans/repay", post(repay))
        .route("/recon", post(recon))
        .layer(axum::middleware::from_fn_with_state(auth, guard))
        .with_state(s)
}
