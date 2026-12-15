package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func controlTestServer(t *testing.T, insecure bool) (*Server, func()) {
	t.Helper()
	st,err:=openStore(filepath.Join(t.TempDir(),"control.journal")); if err!=nil { t.Fatal(err) }
	s:=&Server{store:st,insecure:insecure,keys:map[string]bool{"maker-test-api-key":false,"checker-test-api-key":false}}
	return s,func(){ _=st.close() }
}

func TestTransactionReversalIsCompensatingAndSingleUse(t *testing.T) {
	s,closeFn:=controlTestServer(t,true); defer closeFn()
	a:=Account{ID:"wallet_rev",Name:"Wallet",Currency:"KES",Kind:"liability",NormalSide:"credit"}
	if err:=s.store.append(Event{Kind:"account",Account:&a}); err!=nil { t.Fatal(err) }
	if _,err:=s.store.post("rev-deposit","deposit","fund","KES",1000,[]Entry{{AccountID:"system:cash:KES",Currency:"KES",Debit:1000},{AccountID:a.ID,Currency:"KES",Credit:1000}}); err!=nil { t.Fatal(err) }
	original:=s.store.transactions[0]
	req:=httptest.NewRequest("POST","/transactions/"+original.ID+"/reverse",nil); req.Header.Set("Idempotency-Key","reverse-1")
	rr:=httptest.NewRecorder(); s.reverse(rr,req)
	if rr.Code!=201 { t.Fatalf("reversal status %d: %s",rr.Code,rr.Body.String()) }
	if got:=s.store.balance(a.ID); got!=0 { t.Fatalf("balance after reversal=%d",got) }
	req=httptest.NewRequest("POST","/transactions/"+original.ID+"/reverse",nil); req.Header.Set("Idempotency-Key","reverse-2")
	rr=httptest.NewRecorder(); s.reverse(rr,req)
	if rr.Code!=409 { t.Fatalf("second reversal status=%d",rr.Code) }
}

func TestMakerCheckerRequiresDifferentKeysAndExecutesOnce(t *testing.T) {
	s,closeFn:=controlTestServer(t,false); defer closeFn()
	a:=Account{ID:"wallet_approval",Name:"Wallet",Currency:"KES",Kind:"liability",NormalSide:"credit"}
	if err:=s.store.append(Event{Kind:"account",Account:&a}); err!=nil { t.Fatal(err) }
	if _,err:=s.store.post("approval-fund","deposit","fund","KES",1000,[]Entry{{AccountID:"system:cash:KES",Currency:"KES",Debit:1000},{AccountID:a.ID,Currency:"KES",Credit:1000}}); err!=nil { t.Fatal(err) }
	payload,_:=json.Marshal(map[string]any{"account_id":a.ID,"amount_minor":250})
	req:=httptest.NewRequest("POST","/approvals",strings.NewReader(`{"operation":"withdraw","payload":`+string(payload)+`}`)); req.Header.Set("Authorization","Bearer maker-test-api-key")
	rr:=httptest.NewRecorder(); s.approvals(rr,req)
	if rr.Code!=201 { t.Fatalf("request status=%d %s",rr.Code,rr.Body.String()) }
	var approval ControlRecord
	if err:=json.Unmarshal(rr.Body.Bytes(),&approval); err!=nil { t.Fatal(err) }
	same:=httptest.NewRequest("POST","/approvals/"+approval.ID+"/approve",nil); same.Header.Set("Authorization","Bearer maker-test-api-key")
	rr=httptest.NewRecorder(); s.approvalAction(rr,same)
	if rr.Code!=403 { t.Fatalf("same-key approval status=%d",rr.Code) }
	checker:=httptest.NewRequest("POST","/approvals/"+approval.ID+"/approve",nil); checker.Header.Set("Authorization","Bearer checker-test-api-key")
	rr=httptest.NewRecorder(); s.approvalAction(rr,checker)
	if rr.Code!=200 { t.Fatalf("checker status=%d %s",rr.Code,rr.Body.String()) }
	if got:=s.store.balance(a.ID); got!=750 { t.Fatalf("wallet balance=%d",got) }
}

func TestTransactionLimitsAndAuditTrail(t *testing.T) {
	t.Setenv("FINCORE_MAX_TRANSACTION_MINOR","100")
	t.Setenv("FINCORE_MAX_DAILY_MINOR","0")
	s,closeFn:=controlTestServer(t,true); defer closeFn()
	h:=s.controlMiddleware(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){ w.WriteHeader(204) }))
	req:=httptest.NewRequest("POST","/withdraw",strings.NewReader(`{"amount_minor":101}`))
	rr:=httptest.NewRecorder(); h.ServeHTTP(rr,req)
	if rr.Code!=422 { t.Fatalf("limit status=%d",rr.Code) }
	req=httptest.NewRequest("POST","/loans/disburse",strings.NewReader(`{"principal_minor":101}`))
	rr=httptest.NewRecorder(); h.ServeHTTP(rr,req)
	if rr.Code!=422 { t.Fatalf("loan principal limit status=%d",rr.Code) }
	s.store.mu.RLock(); records:=s.controlRecordsLocked(); s.store.mu.RUnlock()
	found:=false; for _,rec:=range records { if rec.Type=="audit" && rec.Status=="422" { found=true } }
	if !found { t.Fatal("limit rejection was not written to audit trail") }
}

func TestSettlementReportIsPersistedAndMatched(t *testing.T) {
	s,closeFn:=controlTestServer(t,true); defer closeFn()
	a:=Account{ID:"wallet_settle",Name:"Wallet",Currency:"KES",Kind:"liability",NormalSide:"credit"}
	if err:=s.store.append(Event{Kind:"account",Account:&a}); err!=nil { t.Fatal(err) }
	tx,err:=s.store.post("settle-tx","deposit","statement match","KES",500,[]Entry{{AccountID:"system:cash:KES",Currency:"KES",Debit:500},{AccountID:a.ID,Currency:"KES",Credit:500}})
	if err!=nil { t.Fatal(err) }
	body:=`{"lines":[{"reference":"`+tx.Reference+`","amount_minor":500,"currency":"KES"},{"reference":"missing","amount_minor":100,"currency":"KES"}]}`
	req:=httptest.NewRequest("POST","/settlements",strings.NewReader(body))
	rr:=httptest.NewRecorder(); s.settlements(rr,req)
	if rr.Code!=201 || !strings.Contains(rr.Body.String(),"\"matched_count\":1") || !strings.Contains(rr.Body.String(),"\"unmatched_count\":1") { t.Fatalf("unexpected settlement response: %d %s",rr.Code,rr.Body.String()) }
}

func TestWebhookOutboxDeduplicatesAndRejectsUnsafeURLs(t *testing.T) {
	s,closeFn:=controlTestServer(t,true); defer closeFn()
	if err:=s.appendControl(ControlRecord{Type:"webhook_registration",ID:"hook_test",Payload:json.RawMessage(`{"url":"https://example.com","secret_encrypted":"ciphertext"}`)}); err!=nil { t.Fatal(err) }
	tx:=Transaction{ID:"txn_hook_test",Type:"transfer",Currency:"KES",Amount:200,CreatedAt:time.Now().UTC()}
	s.persistWebhookEvent(tx)
	s.persistWebhookEvent(tx)
	s.store.mu.RLock()
	records:=s.controlRecordsLocked()
	s.store.mu.RUnlock()
	count:=0
	for _,rec:=range records { if rec.Type=="webhook_event" && rec.ID=="event_"+tx.ID { count++ } }
	if count!=1 { t.Fatalf("outbox event count=%d want 1",count) }
	if _,err:=validateWebhookURL("http://example.com/hook"); err==nil { t.Fatal("expected non-HTTPS webhook to be rejected") }
	if _,err:=validateWebhookURL("https://127.0.0.1/hook"); err==nil { t.Fatal("expected loopback webhook to be rejected") }
	if isPublicWebhookIP(net.ParseIP("100.64.0.1")) { t.Fatal("expected carrier-grade NAT address to be rejected") }
	if isPublicWebhookIP(net.ParseIP("192.0.2.1")) { t.Fatal("expected documentation address to be rejected") }
}

func TestWebhookSecretEncryptionRequiresAndUsesConfiguredKey(t *testing.T) {
 t.Setenv("FINCORE_WEBHOOK_ENCRYPTION_KEY",base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7},32)))
 ciphertext,err:=encryptWebhookSecret("webhook-secret-value")
 if err!=nil { t.Fatal(err) }
 plain,err:=decryptWebhookSecret(ciphertext)
 if err!=nil || plain!="webhook-secret-value" { t.Fatalf("decrypt failed: %v",err) }
 t.Setenv("FINCORE_WEBHOOK_ENCRYPTION_KEY","")
 if _,err:=encryptWebhookSecret("another-secret"); err==nil { t.Fatal("expected missing encryption key to be rejected") }
}

func TestDailyVolumeLimitRejectsAdditionalLedgerVolume(t *testing.T) {
	t.Setenv("FINCORE_MAX_TRANSACTION_MINOR","0")
	t.Setenv("FINCORE_MAX_DAILY_MINOR","150")
	s,closeFn:=controlTestServer(t,true); defer closeFn()
	a:=Account{ID:"wallet_daily",Name:"Wallet",Currency:"KES",Kind:"liability",NormalSide:"credit",CreatedAt:time.Now().UTC()}
	if err:=s.store.append(Event{Kind:"account",Account:&a}); err!=nil { t.Fatal(err) }
	if _,err:=s.store.post("daily-fund","deposit","fund","KES",100,[]Entry{{AccountID:"system:cash:KES",Currency:"KES",Debit:100},{AccountID:a.ID,Currency:"KES",Credit:100}}); err!=nil { t.Fatal(err) }
	h:=s.controlMiddleware(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){ w.WriteHeader(204) }))
	req:=httptest.NewRequest("POST","/withdraw",strings.NewReader(`{"account_id":"wallet_daily","amount_minor":60}`))
	rr:=httptest.NewRecorder(); h.ServeHTTP(rr,req)
	if rr.Code!=429 { t.Fatalf("daily volume limit status=%d",rr.Code) }
}

func TestDailyLimitDoesNotMixCurrencies(t *testing.T) {
	t.Setenv("FINCORE_MAX_TRANSACTION_MINOR","0")
	t.Setenv("FINCORE_MAX_DAILY_MINOR","100")
	s,closeFn:=controlTestServer(t,true); defer closeFn()
	kes:=Account{ID:"wallet_kes_daily",Name:"KES",Currency:"KES",Kind:"liability",NormalSide:"credit"}
	usd:=Account{ID:"wallet_usd_daily",Name:"USD",Currency:"USD",Kind:"liability",NormalSide:"credit"}
	if err:=s.store.append(Event{Kind:"account",Account:&kes}); err!=nil { t.Fatal(err) }
	if err:=s.store.append(Event{Kind:"account",Account:&usd}); err!=nil { t.Fatal(err) }
	if _,err:=s.store.post("usd-daily-fund","deposit","USD fund","USD",100,[]Entry{{AccountID:"system:cash:USD",Currency:"USD",Debit:100},{AccountID:usd.ID,Currency:"USD",Credit:100}}); err!=nil { t.Fatal(err) }
	h:=s.controlMiddleware(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){ w.WriteHeader(204) }))
	req:=httptest.NewRequest("POST","/withdraw",strings.NewReader(`{"account_id":"wallet_kes_daily","amount_minor":60}`))
	rr:=httptest.NewRecorder(); h.ServeHTTP(rr,req)
	if rr.Code!=204 { t.Fatalf("KES transaction should not count USD volume; status=%d body=%s",rr.Code,rr.Body.String()) }
}

func TestLoanDisbursementReversalCancelsLoan(t *testing.T) {
	s,closeFn:=controlTestServer(t,true); defer closeFn()
	a:=Account{ID:"wallet_loan_reverse",Name:"Wallet",Currency:"KES",Kind:"liability",NormalSide:"credit"}
	if err:=s.store.append(Event{Kind:"account",Account:&a}); err!=nil { t.Fatal(err) }
	loan:=Loan{ID:"loan_reverse",AccountID:a.ID,Principal:1000,Outstanding:1000,Status:"active"}
	tx:=Transaction{ID:"loan_disbursement_tx",Type:"loan_disbursement",Reference:loan.ID,Currency:"KES",Amount:1000,Entries:[]Entry{{AccountID:"system:loans:KES",Currency:"KES",Debit:1000},{AccountID:a.ID,Currency:"KES",Credit:1000}},CreatedAt:time.Now().UTC()}
	if err:=s.store.append(Event{Kind:"loan_disbursement",Tx:&tx,Loan:&loan,IdempotencyKey:"loan-reverse-fund"}); err!=nil { t.Fatal(err) }
	req:=httptest.NewRequest("POST","/transactions/"+tx.ID+"/reverse",nil); req.Header.Set("Idempotency-Key","loan-reverse-1")
	rr:=httptest.NewRecorder(); s.reverse(rr,req)
	if rr.Code!=201 { t.Fatalf("loan disbursement reversal status=%d %s",rr.Code,rr.Body.String()) }
	if got:=s.store.loans[loan.ID]; got.Status!="cancelled" || got.Outstanding!=0 { t.Fatalf("loan after reversal=%+v",got) }
	if got:=s.store.balance(a.ID); got!=0 { t.Fatalf("wallet balance after loan reversal=%d",got) }
}

func TestLoanRepaymentReversalRestoresOutstandingPrincipal(t *testing.T) {
	s,closeFn:=controlTestServer(t,true); defer closeFn()
	a:=Account{ID:"wallet_loan_repay_reverse",Name:"Wallet",Currency:"KES",Kind:"liability",NormalSide:"credit"}
	if err:=s.store.append(Event{Kind:"account",Account:&a}); err!=nil { t.Fatal(err) }
	loan:=Loan{ID:"loan_repay_reverse",AccountID:a.ID,Principal:1000,Outstanding:600,Status:"active"}
	tx:=Transaction{ID:"loan_repayment_tx",Type:"loan_repayment",Reference:loan.ID,Currency:"KES",Amount:400,Entries:[]Entry{{AccountID:a.ID,Currency:"KES",Debit:400},{AccountID:"system:loans:KES",Currency:"KES",Credit:400}},CreatedAt:time.Now().UTC()}
	if err:=s.store.append(Event{Kind:"loan_repayment",Tx:&tx,Loan:&loan,IdempotencyKey:"loan-repayment-original"}); err!=nil { t.Fatal(err) }
	req:=httptest.NewRequest("POST","/transactions/"+tx.ID+"/reverse",nil); req.Header.Set("Idempotency-Key","loan-repayment-reversal")
	rr:=httptest.NewRecorder(); s.reverse(rr,req)
	if rr.Code!=201 { t.Fatalf("loan repayment reversal status=%d %s",rr.Code,rr.Body.String()) }
	if got:=s.store.loans[loan.ID]; got.Status!="active" || got.Outstanding!=1000 { t.Fatalf("loan after repayment reversal=%+v",got) }
}
