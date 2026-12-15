package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"fmt"
	"crypto/sha256"
	"crypto/hmac"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"log"
	"net"
	"net/url"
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

type statusWriter struct { http.ResponseWriter; status int; body bytes.Buffer }
func (w *statusWriter) WriteHeader(code int) { if w.status == 0 { w.status = code }; w.ResponseWriter.WriteHeader(code) }
func (w *statusWriter) Write(p []byte) (int,error) { if w.status == 0 { w.WriteHeader(http.StatusOK) }; _,_ = w.body.Write(p); return w.ResponseWriter.Write(p) }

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


func (s *Server) movementCurrency(path string, body []byte) string {
	var input struct {
		AccountID string `json:"account_id"`
		From string `json:"from_account_id"`
		LoanID string `json:"loan_id"`
	}
	if json.Unmarshal(body,&input)!=nil { return "" }
	accountID:=input.AccountID
	if path=="/transfer" || path=="/fx/convert" { accountID=input.From }
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	if path=="/loans/repay" {
		loan,ok:=s.store.loans[input.LoanID]
		if !ok { return "" }
		accountID=loan.AccountID
	}
	account,ok:=s.store.accounts[accountID]
	if !ok { return "" }
	return account.Currency
}

func (s *Server) dailyVolumeUsed(currency string, maximum int64) int64 {
	if currency=="" || maximum<=0 { return 0 }
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	start:=time.Now().UTC().Truncate(24*time.Hour)
	var used int64
	for _,tx:=range s.store.transactions {
		if tx.Currency!=currency || tx.CreatedAt.Before(start) { continue }
		if tx.Amount>maximum-used { return maximum }
		used+=tx.Amount
	}
	return used
}

func (s *Server) controlMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter,r *http.Request) {
		if r.Method=="POST" && moneyRoute(r.URL.Path) {
			s.limitMu.Lock()
			defer s.limitMu.Unlock()
			body,err:=io.ReadAll(http.MaxBytesReader(w,r.Body,1<<20))
			if err!=nil { fail(w,http.StatusRequestEntityTooLarge,"request body is too large"); s.writeAudit(r,http.StatusRequestEntityTooLarge); return }
			r.Body=io.NopCloser(bytes.NewReader(body))
			var input struct { Amount int64 `json:"amount_minor"`; Principal int64 `json:"principal_minor"` }
			_ = json.Unmarshal(body,&input)
			amount:=input.Amount
			if amount==0 { amount=input.Principal }
			maxTx:=envLimit("FINCORE_MAX_TRANSACTION_MINOR")
			if maxTx>0 && amount>maxTx { fail(w,http.StatusUnprocessableEntity,"transaction exceeds FINCORE_MAX_TRANSACTION_MINOR"); s.writeAudit(r,http.StatusUnprocessableEntity); return }
			maxDay:=envLimit("FINCORE_MAX_DAILY_MINOR")
			if maxDay>0 && amount>0 {
				currency:=s.movementCurrency(r.URL.Path,body)
				if currency!="" {
					used:=s.dailyVolumeUsed(currency,maxDay)
					if amount>maxDay-used { fail(w,http.StatusTooManyRequests,"daily ledger volume limit reached for "+currency); s.writeAudit(r,http.StatusTooManyRequests); return }
				}
			}
			rec:=&statusWriter{ResponseWriter:w}
			next.ServeHTTP(rec,r)
			if rec.status==0 { rec.status=http.StatusOK }
			s.writeAudit(r,rec.status)
			if rec.status>=200 && rec.status<300 { s.queueWebhookEvent(rec.body.Bytes()) }
			return
		}
		rec:=&statusWriter{ResponseWriter:w}
		next.ServeHTTP(rec,r)
		if r.Method=="POST" {
			if rec.status==0 { rec.status=http.StatusOK }
			s.writeAudit(r,rec.status)
			if rec.status>=200 && rec.status<300 { s.queueWebhookEvent(rec.body.Bytes()) }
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
		"scope":"global ledger volume per currency; zero means disabled",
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
	eventKind:="transaction"
	var updatedLoan *Loan
	if original.Type=="loan_disbursement" || original.Type=="loan_repayment" || original.Type=="loan_interest_accrual" {
		loan,ok:=s.store.loans[original.Reference]
		if !ok { fail(w,409,"linked loan record is missing; reversal refused"); return }
		if original.Type=="loan_disbursement" {
			if loan.Status!="active" || loan.Outstanding!=loan.Principal || loan.InterestOutstanding!=0 { fail(w,409,"loan disbursement cannot be reversed after repayments or interest accrual"); return }
			loan.Status="cancelled"
			loan.Outstanding=0
			eventKind="loan_disbursement_reversal"
		} else if original.Type=="loan_repayment" {
			var principalPaid, interestPaid int64
			for _, entry := range original.Entries {
				if entry.AccountID=="system:loans:"+original.Currency { principalPaid += entry.Credit }
				if entry.AccountID=="system:loan_interest_receivable:"+original.Currency { interestPaid += entry.Credit }
			}
			if principalPaid>loan.Principal-loan.Outstanding { fail(w,409,"loan repayment reversal would exceed original principal"); return }
			loan.Outstanding += principalPaid
			loan.InterestOutstanding += interestPaid
			loan.Status="active"
			eventKind="loan_repayment_reversal"
		} else {
			if original.Amount>loan.InterestOutstanding { fail(w,409,"interest accrual cannot be reversed after the interest has been repaid"); return }
			loan.InterestOutstanding -= original.Amount
			eventKind="loan_interest_accrual_reversal"
		}
		updatedLoan=&loan
	}
	if err:=s.store.append(Event{Kind:eventKind,Tx:&tx,Loan:updatedLoan,IdempotencyKey:key}); err!=nil { fail(w,500,"could not persist reversal"); return }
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
	s.store.mu.RLock()
	for _,rec:=range s.controlRecordsLocked() {
		if rec.Type=="approval_decision" && rec.ID==approvalID { s.store.mu.RUnlock(); fail(w,409,"approval has already been decided"); return }
	}
	s.store.mu.RUnlock()
	if maxTx:=envLimit("FINCORE_MAX_TRANSACTION_MINOR"); maxTx>0 && amount>maxTx { fail(w,422,"transaction exceeds FINCORE_MAX_TRANSACTION_MINOR"); return }
	if maxDay:=envLimit("FINCORE_MAX_DAILY_MINOR"); maxDay>0 {
		currency:=s.movementCurrency("/"+request.Operation,request.Payload)
		if currency!="" {
			used:=s.dailyVolumeUsed(currency,maxDay)
			if amount>maxDay-used { fail(w,429,"daily ledger volume limit reached for "+currency); return }
		}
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

type webhookConfig struct { URL string `json:"url"`; SecretEncrypted string `json:"secret_encrypted"` }

func encryptWebhookSecret(secret string) (string,error) {
 key,err:=base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv("FINCORE_WEBHOOK_ENCRYPTION_KEY")))
 if err!=nil || len(key)!=32 { return "",fmt.Errorf("FINCORE_WEBHOOK_ENCRYPTION_KEY must be base64-encoded 32-byte key material") }
 block,err:=aes.NewCipher(key); if err!=nil { return "",err }
 gcm,err:=cipher.NewGCM(block); if err!=nil { return "",err }
 nonce:=make([]byte,gcm.NonceSize()); if _,err=rand.Read(nonce); err!=nil { return "",err }
 sealed:=gcm.Seal(nonce,nonce,[]byte(secret),nil)
 return base64.RawStdEncoding.EncodeToString(sealed),nil
}
func decryptWebhookSecret(encoded string) (string,error) {
 key,err:=base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv("FINCORE_WEBHOOK_ENCRYPTION_KEY")))
 if err!=nil || len(key)!=32 { return "",fmt.Errorf("FINCORE_WEBHOOK_ENCRYPTION_KEY is missing or invalid") }
 sealed,err:=base64.RawStdEncoding.DecodeString(encoded); if err!=nil { return "",err }
 block,err:=aes.NewCipher(key); if err!=nil { return "",err }
 gcm,err:=cipher.NewGCM(block); if err!=nil { return "",err }
 if len(sealed)<gcm.NonceSize() { return "",fmt.Errorf("invalid encrypted webhook secret") }
 nonce,ciphertext:=sealed[:gcm.NonceSize()],sealed[gcm.NonceSize():]
 plain,err:=gcm.Open(nil,nonce,ciphertext,nil); if err!=nil { return "",err }
 return string(plain),nil
}

func isPublicWebhookIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() { return false }
	blocked:=[]string{"100.64.0.0/10","192.0.0.0/24","192.0.2.0/24","198.18.0.0/15","198.51.100.0/24","203.0.113.0/24","240.0.0.0/4","2001:db8::/32","2001:10::/28"}
	for _,raw:=range blocked { _,network,err:=net.ParseCIDR(raw); if err==nil && network.Contains(ip) { return false } }
	return true
}

func validateWebhookURL(raw string) (*url.URL,error) {
	u,err:=url.ParseRequestURI(raw)
	if err!=nil { return nil,err }
	if u.Scheme!="https" || u.Hostname()=="" || u.User!=nil || u.Fragment!="" { return nil,fmt.Errorf("webhook URL must be an HTTPS URL without credentials or fragments") }
	if p:=u.Port(); p!="" && p!="443" { return nil,fmt.Errorf("webhook URL must use port 443") }
	ctx,cancel:=context.WithTimeout(context.Background(),4*time.Second); defer cancel()
	ips,err:=net.DefaultResolver.LookupIPAddr(ctx,u.Hostname())
	if err!=nil || len(ips)==0 { return nil,fmt.Errorf("webhook host could not be resolved") }
	for _,entry:=range ips {
		ip:=entry.IP
		if !isPublicWebhookIP(ip) {
			return nil,fmt.Errorf("webhook host must resolve only to public IP addresses")
		}
	}
	return u,nil
}

func safeWebhookClient(host string) *http.Client {
	dialer:=&net.Dialer{Timeout:4*time.Second,KeepAlive:20*time.Second}
	transport:=&http.Transport{
		TLSClientConfig:&tls.Config{MinVersion:tls.VersionTLS12},
		DialContext:func(ctx context.Context,network,address string)(net.Conn,error){
			_,port,err:=net.SplitHostPort(address); if err!=nil { return nil,err }
			ctx,cancel:=context.WithTimeout(ctx,4*time.Second); defer cancel()
			ips,err:=net.DefaultResolver.LookupIPAddr(ctx,host); if err!=nil { return nil,err }
			for _,entry:=range ips {
				ip:=entry.IP
				if !isPublicWebhookIP(ip) { return nil,fmt.Errorf("webhook host resolved to a non-public address") }
			}
			for _,entry:=range ips {
				conn,err:=dialer.DialContext(ctx,network,net.JoinHostPort(entry.IP.String(),port))
				if err==nil { return conn,nil }
			}
			return nil,fmt.Errorf("could not connect to webhook host")
		},
	}
	return &http.Client{Timeout:8*time.Second,Transport:transport,CheckRedirect:func(*http.Request,[]*http.Request)error{return http.ErrUseLastResponse}}
}

func (s *Server) queueWebhookEvent(response []byte) {
	if len(response)==0 { return }
	var tx Transaction
	if json.Unmarshal(response,&tx)==nil && tx.ID!="" {
		s.persistWebhookEvent(tx); return
	}
	var loan Loan
	if json.Unmarshal(response,&loan)==nil && loan.ID!="" {
		s.store.mu.RLock()
		for _,posted:=range s.store.transactions { if posted.Type=="loan_disbursement" && posted.Reference==loan.ID { tx=posted; break } }
		s.store.mu.RUnlock()
		if tx.ID!="" { s.persistWebhookEvent(tx); return }
	}
	var wrapped map[string]json.RawMessage
	if json.Unmarshal(response,&wrapped)!=nil { return }
	for _,key:=range []string{"transaction","result"} {
		raw:=wrapped[key]; if len(raw)==0 { continue }
		if json.Unmarshal(raw,&tx)==nil && tx.ID!="" { s.persistWebhookEvent(tx); return }
		var nested map[string]json.RawMessage
		if json.Unmarshal(raw,&nested)==nil {
			if item:=nested["transaction"]; len(item)>0 && json.Unmarshal(item,&tx)==nil && tx.ID!="" { s.persistWebhookEvent(tx); return }
		}
	}
}

func (s *Server) persistWebhookEvent(tx Transaction) {
	s.webhookMu.Lock(); defer s.webhookMu.Unlock()
	eventID:="event_"+tx.ID
	s.store.mu.RLock()
	hasRegistration:=false
	for _,rec:=range s.controlRecordsLocked() {
		if rec.Type=="webhook_registration" { hasRegistration=true }
		if rec.Type=="webhook_event" && rec.ID==eventID { s.store.mu.RUnlock(); return }
	}
	s.store.mu.RUnlock()
	if !hasRegistration { return }
	payload,err:=json.Marshal(map[string]any{"id":eventID,"type":"transaction.posted","created_at":time.Now().UTC(),"data":tx})
	if err!=nil { return }
	if err=s.appendControl(ControlRecord{Type:"webhook_event",ID:eventID,Operation:"transaction.posted",Payload:payload,Status:"pending"}); err!=nil { log.Printf("webhook outbox persistence failed: %v",err) }
}

func (s *Server) webhooks(w http.ResponseWriter,r *http.Request) {
	switch r.Method {
	case "GET":
		s.store.mu.RLock(); defer s.store.mu.RUnlock()
		out:=make([]map[string]any,0)
		for _,rec:=range s.controlRecordsLocked() {
			if rec.Type!="webhook_registration" { continue }
			var cfg webhookConfig; if json.Unmarshal(rec.Payload,&cfg)!=nil { continue }
			out=append(out,map[string]any{"id":rec.ID,"url":cfg.URL,"created_at":rec.CreatedAt})
		}
		jsonOut(w,200,map[string]any{"webhooks":out,"count":len(out)})
	case "POST":
		var in struct { URL string `json:"url"` }
		if err:=decode(r,&in); err!=nil { fail(w,400,"invalid webhook registration"); return }
		u,err:=validateWebhookURL(in.URL); if err!=nil { fail(w,422,err.Error()); return }
		secretBytes:=make([]byte,32)
		if _,err=rand.Read(secretBytes); err!=nil { fail(w,500,"could not generate webhook secret"); return }
		secret:=base64.RawURLEncoding.EncodeToString(secretBytes)
		encrypted,err:=encryptWebhookSecret(secret)
		if err!=nil { fail(w,503,err.Error()); return }
		payload,_:=json.Marshal(webhookConfig{URL:u.String(),SecretEncrypted:encrypted})
		rec:=ControlRecord{Type:"webhook_registration",ID:id("hook"),Payload:payload,Status:"active"}
		if err=s.appendControl(rec); err!=nil { fail(w,500,"could not persist webhook registration"); return }
		jsonOut(w,201,map[string]any{"id":rec.ID,"url":u.String(),"secret":secret,"message":"Store this signing secret now; it will not be shown again."})
	default: fail(w,405,"method not allowed")
	}
}

func (s *Server) webhookAction(w http.ResponseWriter,r *http.Request) {
	if r.Method!="POST" { fail(w,405,"method not allowed"); return }
	path:=strings.Trim(strings.TrimPrefix(r.URL.Path,"/webhooks/"),"/")
	if !strings.HasSuffix(path,"/deliver") { fail(w,404,"webhook action not found"); return }
	hookID:=strings.TrimSuffix(path,"/deliver")
	if hookID=="" || strings.Contains(hookID,"/") { fail(w,404,"webhook not found"); return }
	s.webhookMu.Lock(); defer s.webhookMu.Unlock()
	s.store.mu.RLock()
	records:=s.controlRecordsLocked()
	s.store.mu.RUnlock()
	var cfg webhookConfig
	found:=false
	var registeredAt time.Time
	events:=make([]ControlRecord,0)
	delivered:=map[string]bool{}
	for _,rec:=range records {
		if rec.Type=="webhook_registration" && rec.ID==hookID { found=json.Unmarshal(rec.Payload,&cfg)==nil; registeredAt=rec.CreatedAt }
		if rec.Type=="webhook_delivery" && rec.Status=="delivered" && rec.Details!=nil && rec.Details["webhook_id"]==hookID {
			if eventID,ok:=rec.Details["event_id"].(string); ok { delivered[eventID]=true }
		}
	}
	for _,rec:=range records {
		if rec.Type=="webhook_event" && !rec.CreatedAt.Before(registeredAt) { events=append(events,rec) }
	}
	if !found { fail(w,404,"webhook not found"); return }
	u,err:=validateWebhookURL(cfg.URL); if err!=nil { fail(w,422,"webhook destination is no longer considered safe"); return }
	secret,err:=decryptWebhookSecret(cfg.SecretEncrypted); if err!=nil { fail(w,503,"webhook encryption key is missing or invalid"); return }
	sent,failed:=0,0
	for _,event:=range events {
		if delivered[event.ID] { continue }
		if sent+failed>=100 { break }
		reqBody:=bytes.NewReader(event.Payload)
		ctx,cancel:=context.WithTimeout(r.Context(),10*time.Second)
		req,reqErr:=http.NewRequestWithContext(ctx,"POST",u.String(),reqBody)
		if reqErr!=nil { cancel(); failed++; continue }
		mac:=hmac.New(sha256.New,[]byte(secret)); _,_=mac.Write(event.Payload)
		req.Header.Set("Content-Type","application/json")
		req.Header.Set("X-FinCore-Event",event.Operation)
		req.Header.Set("X-FinCore-Event-ID",event.ID)
		req.Header.Set("X-FinCore-Signature","sha256="+hex.EncodeToString(mac.Sum(nil)))
		resp,sendErr:=safeWebhookClient(u.Hostname()).Do(req)
		httpStatus:=0
		if resp!=nil { if sendErr==nil { httpStatus=resp.StatusCode }; _,_=io.Copy(io.Discard,io.LimitReader(resp.Body,1024)); _=resp.Body.Close() }
		cancel()
		status:="failed"
		if sendErr==nil && httpStatus>=200 && httpStatus<300 { status="delivered"; sent++ } else { failed++ }
		details:=map[string]any{"webhook_id":hookID,"event_id":event.ID,"http_status":httpStatus}
		if sendErr!=nil { details["error"]=sendErr.Error() }
		if err:=s.appendControl(ControlRecord{Type:"webhook_delivery",ID:id("delivery"),Actor:actorFingerprint(r,s.insecure),Status:status,Details:details}); err!=nil { log.Printf("webhook delivery record failed: %v",err) }
	}
	remaining:=0
	for _,event:=range events { if !delivered[event.ID] { remaining++ } }
	remaining-=sent
	if remaining<0 { remaining=0 }
	jsonOut(w,200,map[string]any{"webhook_id":hookID,"delivered":sent,"failed":failed,"processed":sent+failed,"remaining":remaining})
}

func (s *Server) runWebhookDispatcher(ctx context.Context, interval time.Duration) {
	if interval<=0 { interval=30*time.Second }
	ticker:=time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done(): return
		case <-ticker.C:
			s.store.mu.RLock()
			ids:=make([]string,0)
			for _,rec:=range s.controlRecordsLocked() { if rec.Type=="webhook_registration" { ids=append(ids,rec.ID) } }
			s.store.mu.RUnlock()
			for _,hookID:=range ids {
				req:=httptest.NewRequest("POST","/webhooks/"+hookID+"/deliver",nil)
				rec:=httptest.NewRecorder()
				s.webhookAction(rec,req)
				if rec.Code!=http.StatusOK { log.Printf("webhook dispatcher for %s returned HTTP %d",hookID,rec.Code) }
			}
		}
	}
}
