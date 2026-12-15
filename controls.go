package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"log"
	"os"
	"strconv"
	"strings"
	"time"
)

type ControlRecord struct {
	Type string `json:"type"`
	ID string `json:"id,omitempty"`
	Actor string `json:"actor,omitempty"`
	Operation string `json:"operation,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Status string `json:"status,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Details map[string]any `json:"details,omitempty"`
}

type statusWriter struct { http.ResponseWriter; status int }
func (w *statusWriter) WriteHeader(code int) { if w.status == 0 { w.status = code }; w.ResponseWriter.WriteHeader(code) }
func (w *statusWriter) Write(p []byte) (int,error) { if w.status == 0 { w.WriteHeader(http.StatusOK) }; return w.ResponseWriter.Write(p) }

func actorFingerprint(r *http.Request, insecure bool) string {
	if insecure { return "insecure-mode" }
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (s *Server) appendControl(rec ControlRecord) error {
	rec.CreatedAt = time.Now().UTC()
	raw, err := json.Marshal(rec)
	if err != nil { return err }
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	return s.store.append(Event{Kind:"extension", Extra:raw})
}

func (s *Server) controlRecordsLocked() []ControlRecord {
	out := make([]ControlRecord,0,len(s.store.extensions))
	for _, raw := range s.store.extensions {
		var rec ControlRecord
		if json.Unmarshal(raw,&rec)==nil { out=append(out,rec) }
	}
	return out
}

func (s *Server) writeAudit(r *http.Request, status int) {
	rec := ControlRecord{Type:"audit",Actor:actorFingerprint(r,s.insecure),Operation:r.Method+" "+r.URL.Path,Status:strconv.Itoa(status)}
	if err:=s.appendControl(rec); err!=nil { log.Printf("audit persistence failed: %v",err) }
}

func moneyRoute(path string) bool {
	switch path {
	case "/deposit","/withdraw","/transfer","/fx/convert","/loans/disburse","/loans/repay":
		return true
	default: return false
	}
}

func envLimit(name string) int64 {
	raw:=strings.TrimSpace(os.Getenv(name)); if raw=="" { return 0 }
	v,err:=strconv.ParseInt(raw,10,64); if err!=nil || v<0 { return 0 }; return v
}

func (s *Server) controlMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter,r *http.Request) {
		if r.Method=="POST" && moneyRoute(r.URL.Path) {
			s.limitMu.Lock()
			defer s.limitMu.Unlock()
			body,err:=io.ReadAll(http.MaxBytesReader(w,r.Body,1<<20))
			if err!=nil { fail(w,http.StatusRequestEntityTooLarge,"request body is too large"); s.writeAudit(r,http.StatusRequestEntityTooLarge); return }
			r.Body=io.NopCloser(bytes.NewReader(body))
			var input struct { Amount int64 `json:"amount_minor"` }
			_ = json.Unmarshal(body,&input)
			maxTx:=envLimit("FINCORE_MAX_TRANSACTION_MINOR")
			if maxTx>0 && input.Amount>maxTx { fail(w,http.StatusUnprocessableEntity,"transaction exceeds FINCORE_MAX_TRANSACTION_MINOR"); s.writeAudit(r,http.StatusUnprocessableEntity); return }
			maxDay:=envLimit("FINCORE_MAX_DAILY_MINOR")
			if maxDay>0 && input.Amount>0 {
				s.store.mu.RLock()
				var used int64
				start:=time.Now().UTC().Truncate(24*time.Hour)
				for _,tx:=range s.store.transactions { if !tx.CreatedAt.Before(start) { used+=tx.Amount } }
				s.store.mu.RUnlock()
				if used>maxDay || input.Amount>maxDay-used { fail(w,http.StatusTooManyRequests,"daily ledger volume limit reached"); s.writeAudit(r,http.StatusTooManyRequests); return }
			}
			rec:=&statusWriter{ResponseWriter:w}
			next.ServeHTTP(rec,r)
			if rec.status==0 { rec.status=http.StatusOK }
			s.writeAudit(r,rec.status)
			return
		}
		rec:=&statusWriter{ResponseWriter:w}
		next.ServeHTTP(rec,r)
		if r.Method=="POST" {
			if rec.status==0 { rec.status=http.StatusOK }
			s.writeAudit(r,rec.status)
		}
	})
}

func (s *Server) auditLog(w http.ResponseWriter,r *http.Request) {
	if r.Method!="GET" { fail(w,405,"method not allowed"); return }
	s.store.mu.RLock(); defer s.store.mu.RUnlock()
	all:=s.controlRecordsLocked()
	out:=make([]ControlRecord,0)
	for _,rec:=range all { if rec.Type=="audit" { out=append(out,rec) } }
	if len(out)>500 { out=out[len(out)-500:] }
	jsonOut(w,200,map[string]any{"audit_events":out,"count":len(out)})
}

func (s *Server) limits(w http.ResponseWriter,r *http.Request) {
	if r.Method!="GET" { fail(w,405,"method not allowed"); return }
	jsonOut(w,200,map[string]any{
		"max_transaction_minor":envLimit("FINCORE_MAX_TRANSACTION_MINOR"),
		"max_daily_minor":envLimit("FINCORE_MAX_DAILY_MINOR"),
		"scope":"global ledger volume; zero means disabled",
	})
}

func (s *Server) reverse(w http.ResponseWriter,r *http.Request) {
	if r.Method!="POST" { fail(w,405,"method not allowed"); return }
	path:=strings.Trim(strings.TrimPrefix(r.URL.Path,"/transactions/"),"/")
	if !strings.HasSuffix(path,"/reverse") { fail(w,404,"transaction route not found"); return }
	originalID:=strings.TrimSuffix(path,"/reverse")
	if originalID=="" || strings.Contains(originalID,"/") { fail(w,404,"transaction not found"); return }
	key:=strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key=="" { fail(w,400,"Idempotency-Key header is required"); return }
	s.store.mu.Lock(); defer s.store.mu.Unlock()
	if old,ok:=s.store.idempotency[key]; ok { jsonOut(w,200,old); return }
	var original *Transaction
	for i:=range s.store.transactions { if s.store.transactions[i].ID==originalID { original=&s.store.transactions[i]; break } }
	if original==nil { fail(w,404,"transaction not found"); return }
	if original.Type=="reversal" { fail(w,422,"a reversal cannot itself be reversed"); return }
	for _,tx:=range s.store.transactions { if tx.Type=="reversal" && tx.Reference==original.ID { fail(w,409,"transaction has already been reversed"); return } }
	inverse:=make([]Entry,0,len(original.Entries))
	for _,entry:=range original.Entries {
		inverse=append(inverse,Entry{AccountID:entry.AccountID,Currency:entry.Currency,Debit:entry.Credit,Credit:entry.Debit})
	}
	// A reversal must not drive a customer liability account below zero.
	for _,entry:=range inverse {
		a,ok:=s.store.accounts[entry.AccountID]
		if !ok { continue }
		change:=entry.Credit-entry.Debit
		if a.NormalSide=="debit" { change=entry.Debit-entry.Credit }
		if s.store.balance(a.ID)+change<0 { fail(w,422,"reversal would create a negative customer balance"); return }
	}
	tx:=Transaction{ID:id("txn"),Type:"reversal",Reference:original.ID,Description:"Reversal of "+original.ID,Currency:original.Currency,Amount:original.Amount,Entries:inverse,CreatedAt:time.Now().UTC()}
	if err:=s.store.append(Event{Kind:"transaction",Tx:&tx,IdempotencyKey:key}); err!=nil { fail(w,500,"could not persist reversal"); return }
	jsonOut(w,201,tx)
}

func (s *Server) approvals(w http.ResponseWriter,r *http.Request) {
	switch r.Method {
	case "GET":
		s.store.mu.RLock(); defer s.store.mu.RUnlock()
		records:=s.controlRecordsLocked()
		requests:=map[string]ControlRecord{}
		decisions:=map[string]ControlRecord{}
		for _,rec:=range records {
			if rec.Type=="approval_request" { requests[rec.ID]=rec }
			if rec.Type=="approval_decision" { decisions[rec.ID]=rec }
		}
		out:=make([]ControlRecord,0,len(requests))
		for id,rec:=range requests { if decision,ok:=decisions[id]; ok { rec.Status=decision.Status }; out=append(out,rec) }
		jsonOut(w,200,map[string]any{"approvals":out,"count":len(out)})
	case "POST":
		if s.insecure { fail(w,403,"maker-checker approvals require authenticated API keys"); return }
		var in struct { Operation string `json:"operation"`; Payload json.RawMessage `json:"payload"` }
		if err:=decode(r,&in); err!=nil { fail(w,400,"invalid approval request"); return }
		if in.Operation!="withdraw" && in.Operation!="transfer" { fail(w,400,"only withdraw and transfer operations can be submitted for approval"); return }
		var check map[string]any
		if len(in.Payload)==0 || json.Unmarshal(in.Payload,&check)!=nil { fail(w,400,"payload must be a valid JSON object"); return }
		var amount int64
		if v,ok:=check["amount_minor"].(float64); ok { amount=int64(v) }
		if amount<=0 { fail(w,400,"payload amount_minor must be positive"); return }
		rec:=ControlRecord{Type:"approval_request",ID:id("approval"),Actor:actorFingerprint(r,false),Operation:in.Operation,Payload:in.Payload,Status:"pending"}
		if err:=s.appendControl(rec); err!=nil { fail(w,500,"could not persist approval request"); return }
		jsonOut(w,201,rec)
	default: fail(w,405,"method not allowed")
	}
}

func (s *Server) approvalAction(w http.ResponseWriter,r *http.Request) {
	if r.Method!="POST" { fail(w,405,"method not allowed"); return }
	if s.insecure { fail(w,403,"maker-checker approvals require authenticated API keys"); return }
	idPath:=strings.Trim(strings.TrimPrefix(r.URL.Path,"/approvals/"),"/")
	if !strings.HasSuffix(idPath,"/approve") { fail(w,404,"approval route not found"); return }
	approvalID:=strings.TrimSuffix(idPath,"/approve")
	if approvalID=="" || strings.Contains(approvalID,"/") { fail(w,404,"approval not found"); return }
	s.store.mu.RLock()
	records:=s.controlRecordsLocked()
	s.store.mu.RUnlock()
	var request *ControlRecord
	decided:=false
	for i:=range records {
		if records[i].ID==approvalID && records[i].Type=="approval_request" { request=&records[i] }
		if records[i].ID==approvalID && records[i].Type=="approval_decision" { decided=true }
	}
	if request==nil { fail(w,404,"approval not found"); return }
	if decided { fail(w,409,"approval has already been decided"); return }
	approver:=actorFingerprint(r,false)
	if approver==request.Actor { fail(w,403,"a different API key must approve this operation"); return }
	var payload map[string]json.RawMessage
	if err:=json.Unmarshal(request.Payload,&payload); err!=nil { fail(w,400,"stored approval payload is invalid"); return }
	var amount int64
	if err:=json.Unmarshal(payload["amount_minor"],&amount); err!=nil || amount<=0 { fail(w,400,"stored approval amount is invalid"); return }
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	if maxTx:=envLimit("FINCORE_MAX_TRANSACTION_MINOR"); maxTx>0 && amount>maxTx { fail(w,422,"transaction exceeds FINCORE_MAX_TRANSACTION_MINOR"); return }
	if maxDay:=envLimit("FINCORE_MAX_DAILY_MINOR"); maxDay>0 {
		s.store.mu.RLock()
		var used int64
		start:=time.Now().UTC().Truncate(24*time.Hour)
		for _,tx:=range s.store.transactions { if !tx.CreatedAt.Before(start) { used+=tx.Amount } }
		s.store.mu.RUnlock()
		if used>maxDay || amount>maxDay-used { fail(w,429,"daily ledger volume limit reached"); return }
	}
	target:="/"+request.Operation
	req:=httptest.NewRequest("POST",target,bytes.NewReader(request.Payload))
	req.Header.Set("Idempotency-Key","approval-"+approvalID)
	recorder:=httptest.NewRecorder()
	if request.Operation=="withdraw" { s.withdraw(recorder,req) } else { s.transfer(recorder,req) }
	if recorder.Code<200 || recorder.Code>=300 { w.Header().Set("Content-Type","application/json"); w.WriteHeader(recorder.Code); _,_=w.Write(recorder.Body.Bytes()); return }
	decision:=ControlRecord{Type:"approval_decision",ID:approvalID,Actor:approver,Status:"approved",Details:map[string]any{"transaction_response":json.RawMessage(recorder.Body.Bytes())}}
	if err:=s.appendControl(decision); err!=nil { fail(w,500,"transaction executed but approval decision could not be persisted; inspect ledger before retrying"); return }
	jsonOut(w,200,map[string]any{"approval_id":approvalID,"status":"approved","result":json.RawMessage(recorder.Body.Bytes())})
}


type SettlementLine struct {
	Reference string `json:"reference"`
	Amount int64 `json:"amount_minor"`
	Currency string `json:"currency"`
}
func (s *Server) settlements(w http.ResponseWriter,r *http.Request) {
	switch r.Method {
	case "GET":
		s.store.mu.RLock(); defer s.store.mu.RUnlock()
		records:=s.controlRecordsLocked()
		out:=make([]ControlRecord,0)
		for _,rec:=range records { if rec.Type=="settlement" { out=append(out,rec) } }
		jsonOut(w,200,map[string]any{"settlements":out,"count":len(out)})
	case "POST":
		var in struct { Lines []SettlementLine `json:"lines"` }
		if err:=decode(r,&in); err!=nil { fail(w,400,"invalid settlement statement"); return }
		if len(in.Lines)==0 || len(in.Lines)>10000 { fail(w,400,"lines must contain between 1 and 10000 statement rows"); return }
		s.store.mu.RLock()
		matched:=make([]string,0)
		unmatched:=make([]SettlementLine,0)
		seen:=map[string]bool{}
		for _,line:=range in.Lines {
			found:=false
			if line.Reference!="" && line.Amount>0 && validCurrency(line.Currency) && !seen[line.Reference] {
				for _,tx:=range s.store.transactions {
					if tx.Reference==line.Reference && tx.Amount==line.Amount && tx.Currency==line.Currency { found=true; break }
				}
			}
			if found { matched=append(matched,line.Reference) } else { unmatched=append(unmatched,line) }
			seen[line.Reference]=true
		}
		s.store.mu.RUnlock()
		rec:=ControlRecord{Type:"settlement",ID:id("settlement"),Actor:actorFingerprint(r,s.insecure),Status:"completed",Details:map[string]any{"statement_count":len(in.Lines),"matched_count":len(matched),"unmatched_count":len(unmatched),"matched_references":matched,"unmatched_lines":unmatched}}
		if err:=s.appendControl(rec); err!=nil { fail(w,500,"could not persist settlement report"); return }
		jsonOut(w,201,rec)
	default: fail(w,405,"method not allowed")
	}
}
func (s *Server) settlementDetail(w http.ResponseWriter,r *http.Request) {
	if r.Method!="GET" { fail(w,405,"method not allowed"); return }
	idPath:=strings.Trim(strings.TrimPrefix(r.URL.Path,"/settlements/"),"/")
	if idPath=="" || strings.Contains(idPath,"/") { fail(w,404,"settlement not found"); return }
	s.store.mu.RLock(); defer s.store.mu.RUnlock()
	for _,rec:=range s.controlRecordsLocked() { if rec.Type=="settlement" && rec.ID==idPath { jsonOut(w,200,rec); return } }
	fail(w,404,"settlement not found")
}
