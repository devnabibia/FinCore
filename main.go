package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"embed"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

//go:embed website/index.html
var websiteFS embed.FS

type Account struct {
	ID string `json:"id"`
	Name string `json:"name"`
	Currency string `json:"currency"`
	Kind string `json:"kind"`
	NormalSide string `json:"normal_side"`
	CreatedAt time.Time `json:"created_at"`
}
type Entry struct {
	AccountID string `json:"account_id"`
	Currency string `json:"currency"`
	Debit int64 `json:"debit"`
	Credit int64 `json:"credit"`
}
type Transaction struct {
	ID string `json:"id"`
	Type string `json:"type"`
	Reference string `json:"reference"`
	Description string `json:"description"`
	Currency string `json:"currency"`
	Amount int64 `json:"amount_minor"`
	Entries []Entry `json:"entries"`
	CreatedAt time.Time `json:"created_at"`
}
type Loan struct {
	ID string `json:"id"`
	AccountID string `json:"account_id"`
	Principal int64 `json:"principal_minor"`
	AnnualRateBPS int64 `json:"annual_rate_bps"`
	Months int `json:"months"`
	Outstanding int64 `json:"outstanding_minor"`
	InterestOutstanding int64 `json:"interest_outstanding_minor"`
	LastAccrualPeriod string `json:"last_interest_accrual_period,omitempty"`
	Status string `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}
type Event struct {
	Kind string `json:"kind"`
	Account *Account `json:"account,omitempty"`
	Tx *Transaction `json:"transaction,omitempty"`
	Loan *Loan `json:"loan,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	FXBase string `json:"fx_base,omitempty"`
	FXQuote string `json:"fx_quote,omitempty"`
	FXRate int64 `json:"fx_rate,omitempty"`
	Extra json.RawMessage `json:"extra,omitempty"`
}
type Store struct {
	mu sync.RWMutex
	file *os.File
	db *sql.DB
	lockConn *sql.Conn
	accounts map[string]Account
	transactions []Transaction
	loans map[string]Loan
	idempotency map[string]Transaction
	fx map[string]int64
	extensions []json.RawMessage
	started time.Time
}
func openStore(path string) (*Store,error) {
	f,err:=os.OpenFile(path,os.O_CREATE|os.O_RDWR|os.O_APPEND,0600); if err!=nil{return nil,err}
	s:=&Store{file:f,accounts:map[string]Account{},loans:map[string]Loan{},idempotency:map[string]Transaction{},fx:map[string]int64{},started:time.Now()}
	if _,err=f.Seek(0,io.SeekStart);err!=nil{return nil,err}
	sc:=bufio.NewScanner(f); sc.Buffer(make([]byte,64*1024),4*1024*1024)
	for sc.Scan(){var e Event;if err=json.Unmarshal(sc.Bytes(),&e);err!=nil{f.Close();return nil,fmt.Errorf("journal recovery: %w",err)};s.apply(e)}
	if err=sc.Err();err!=nil{f.Close();return nil,err}
	_,err=f.Seek(0,io.SeekEnd);return s,err
}
func(s *Store) apply(e Event){switch e.Kind{case "account":if e.Account!=nil{s.accounts[e.Account.ID]=*e.Account};case "transaction":if e.Tx!=nil{s.transactions=append(s.transactions,*e.Tx);if e.IdempotencyKey!=""{s.idempotency[e.IdempotencyKey]=*e.Tx}};case "loan_disbursement":if e.Tx!=nil{s.transactions=append(s.transactions,*e.Tx);if e.IdempotencyKey!=""{s.idempotency[e.IdempotencyKey]=*e.Tx}};if e.Loan!=nil{s.loans[e.Loan.ID]=*e.Loan};case "loan_interest_accrual","loan_repayment":if e.Tx!=nil{s.transactions=append(s.transactions,*e.Tx);if e.IdempotencyKey!=""{s.idempotency[e.IdempotencyKey]=*e.Tx}};if e.Loan!=nil{s.loans[e.Loan.ID]=*e.Loan};case "loan_disbursement_reversal","loan_repayment_reversal","loan_interest_accrual_reversal":if e.Tx!=nil{s.transactions=append(s.transactions,*e.Tx);if e.IdempotencyKey!=""{s.idempotency[e.IdempotencyKey]=*e.Tx}};if e.Loan!=nil{s.loans[e.Loan.ID]=*e.Loan};case "loan":if e.Loan!=nil{s.loans[e.Loan.ID]=*e.Loan};case "fx":if e.FXBase!=""&&e.FXQuote!=""{s.fx[e.FXBase+":"+e.FXQuote]=e.FXRate};case "extension":if len(e.Extra)>0{s.extensions=append(s.extensions,append(json.RawMessage(nil),e.Extra...))}}}
func(s *Store) append(e Event)error{b,err:=json.Marshal(e);if err!=nil{return err};if s.db!=nil{if _,err=s.db.Exec("INSERT INTO fincore.fincore_events (payload) VALUES ($1::jsonb)",string(b));err!=nil{return err};s.apply(e);return nil};if s.file==nil{return errors.New("no persistence backend configured")};if _,err=s.file.Write(append(b,10));err!=nil{return err};if err=s.file.Sync();err!=nil{return err};s.apply(e);return nil}
func(s *Store) close()error{if s.lockConn!=nil{_,_ = s.lockConn.ExecContext(context.Background(),"SELECT pg_advisory_unlock(714202612)") ;_ = s.lockConn.Close()};if s.db!=nil{return s.db.Close()};if s.file!=nil{return s.file.Close()};return nil}
func id(prefix string)string{return fmt.Sprintf("%s_%d",prefix,time.Now().UnixNano())}
func validCurrency(c string)bool{return len(c)==3&&c==strings.ToUpper(c)}
func(s *Store) balance(accountID string)int64{a,ok:=s.accounts[accountID];if !ok{return 0};var n int64;for _,t:=range s.transactions{for _,e:=range t.Entries{if e.AccountID==accountID{if a.NormalSide=="credit"{n+=e.Credit-e.Debit}else{n+=e.Debit-e.Credit}}}};return n}
func(s *Store) post(key,typ,desc,currency string,amount int64,entries []Entry)(Transaction,error){
	if key==""{return Transaction{},errors.New("Idempotency-Key header is required")}
	if old,ok:=s.idempotency[key];ok{return old,nil}
	if amount<=0{return Transaction{},errors.New("amount_minor must be greater than zero")}
	var deb,cred int64;for _,e:=range entries{if e.Currency!=currency{return Transaction{},errors.New("all ledger entries must use the transaction currency")};deb+=e.Debit;cred+=e.Credit}
	if deb!=cred||deb!=amount{return Transaction{},errors.New("unbalanced ledger transaction")}
	t:=Transaction{ID:id("txn"),Type:typ,Reference:id("ref"),Description:desc,Currency:currency,Amount:amount,Entries:entries,CreatedAt:time.Now().UTC()}
	if err:=s.append(Event{Kind:"transaction",Tx:&t,IdempotencyKey:key});err!=nil{return Transaction{},err};return t,nil
}

func openPostgresStore(dsn string)(*Store,error){
 db,err:=sql.Open("pgx",dsn);if err!=nil{return nil,err}
 db.SetMaxOpenConns(5);db.SetMaxIdleConns(2);db.SetConnMaxLifetime(30*time.Minute)
 ctx,cancel:=context.WithTimeout(context.Background(),15*time.Second);defer cancel()
 if err=db.PingContext(ctx);err!=nil{db.Close();return nil,fmt.Errorf("postgres connection: %w",err)}
 if _,err=db.ExecContext(ctx,`CREATE SCHEMA IF NOT EXISTS fincore; CREATE TABLE IF NOT EXISTS fincore.fincore_events (sequence BIGSERIAL PRIMARY KEY, payload JSONB NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT NOW())`);err!=nil{db.Close();return nil,fmt.Errorf("postgres schema: %w",err)}
 if _,err=db.ExecContext(ctx,`ALTER TABLE fincore.fincore_events ENABLE ROW LEVEL SECURITY`);err!=nil{db.Close();return nil,fmt.Errorf("postgres RLS: %w",err)}
 if _,err=db.ExecContext(ctx,`REVOKE ALL ON SCHEMA fincore FROM PUBLIC; REVOKE ALL ON TABLE fincore.fincore_events FROM PUBLIC`);err!=nil{db.Close();return nil,fmt.Errorf("postgres table grants: %w",err)}
 if _,err=db.ExecContext(ctx,`DO $$ BEGIN IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='anon') THEN EXECUTE 'REVOKE ALL ON SCHEMA fincore FROM anon'; EXECUTE 'REVOKE ALL ON TABLE fincore.fincore_events FROM anon'; END IF; IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname='authenticated') THEN EXECUTE 'REVOKE ALL ON SCHEMA fincore FROM authenticated'; EXECUTE 'REVOKE ALL ON TABLE fincore.fincore_events FROM authenticated'; END IF; END $$`);err!=nil{db.Close();return nil,fmt.Errorf("postgres API role grants: %w",err)}
 conn,err:=db.Conn(ctx);if err!=nil{db.Close();return nil,err}
 var locked bool
 if err=conn.QueryRowContext(ctx,"SELECT pg_try_advisory_lock(714202612)").Scan(&locked);err!=nil||!locked{conn.Close();db.Close();if err!=nil{return nil,err};return nil,errors.New("another FinCore instance already holds the PostgreSQL ledger lock")}
 s:=&Store{db:db,lockConn:conn,accounts:map[string]Account{},loans:map[string]Loan{},idempotency:map[string]Transaction{},fx:map[string]int64{},started:time.Now()}
 rows,err:=db.QueryContext(ctx,"SELECT payload FROM fincore.fincore_events ORDER BY sequence")
 if err!=nil{s.close();return nil,err}
 defer rows.Close()
 for rows.Next(){var raw []byte;var e Event;if err=rows.Scan(&raw);err!=nil{s.close();return nil,err};if err=json.Unmarshal(raw,&e);err!=nil{s.close();return nil,fmt.Errorf("postgres event recovery: %w",err)};s.apply(e)}
 if err=rows.Err();err!=nil{s.close();return nil,err}
 return s,nil
}

type Server struct{store *Store; keys map[string]bool; insecure bool; limitMu sync.Mutex; webhookMu sync.Mutex}
func jsonOut(w http.ResponseWriter,status int,v any){w.Header().Set("Content-Type","application/json");w.WriteHeader(status);_ = json.NewEncoder(w).Encode(v)}
func fail(w http.ResponseWriter,status int,msg string){jsonOut(w,status,map[string]any{"error":msg})}
func decode(r *http.Request,v any)error{d:=json.NewDecoder(http.MaxBytesReader(nil,r.Body,1<<20));d.DisallowUnknownFields();return d.Decode(v)}
func(s *Server) auth(next http.HandlerFunc)http.HandlerFunc{return func(w http.ResponseWriter,r *http.Request){if r.URL.Path=="/health"{next(w,r);return};if s.insecure{next(w,r);return};h:=strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"),"Bearer "));if h==""||h==r.Header.Get("Authorization"){fail(w,401,"missing bearer token");return};ro,ok:=s.keys[h];if !ok{fail(w,401,"invalid bearer token");return};if ro&&r.Method!="GET"&&r.URL.Path!="/health"{fail(w,403,"read-only API key");return};next(w,r)}}
func(s *Server) handler()http.Handler{
	m:=http.NewServeMux()
	m.HandleFunc("/",func(w http.ResponseWriter,r *http.Request){if r.URL.Path!="/" {http.NotFound(w,r);return};w.Header().Set("Content-Type","text/html; charset=utf-8");http.ServeFileFS(w,r,websiteFS,"website/index.html")})
	m.HandleFunc("/health",s.auth(s.health))
	m.HandleFunc("/accounts",s.auth(s.accounts))
	m.HandleFunc("/accounts/",s.auth(s.account));m.HandleFunc("/transactions",s.auth(s.transactions))
	m.HandleFunc("/deposit",s.auth(s.deposit));m.HandleFunc("/withdraw",s.auth(s.withdraw));m.HandleFunc("/transfer",s.auth(s.transfer))
	m.HandleFunc("/fx/rates",s.auth(s.fxRates));m.HandleFunc("/fx/convert",s.auth(s.fxConvert))
	m.HandleFunc("/loans/schedule",s.auth(s.loanSchedule));m.HandleFunc("/loans/disburse",s.auth(s.loanDisburse));m.HandleFunc("/loans/accrue-interest",s.auth(s.loanAccrueInterest));m.HandleFunc("/loans/repay",s.auth(s.loanRepay))
	m.HandleFunc("/recon",s.auth(s.recon));m.HandleFunc("/trial",s.auth(s.trial));m.HandleFunc("/admin/stats",s.auth(s.stats));m.HandleFunc("/admin/snapshot",s.auth(s.snapshot))
	m.HandleFunc("/transactions/",s.auth(s.reverse))
	m.HandleFunc("/admin/audit",s.auth(s.auditLog))
	m.HandleFunc("/admin/limits",s.auth(s.limits))
	m.HandleFunc("/approvals",s.auth(s.approvals))
	m.HandleFunc("/approvals/",s.auth(s.approvalAction))
	m.HandleFunc("/settlements",s.auth(s.settlements))
	m.HandleFunc("/settlements/",s.auth(s.settlementDetail))
	m.HandleFunc("/webhooks",s.auth(s.webhooks))
	m.HandleFunc("/webhooks/",s.auth(s.webhookAction))
	return securityHeaders(s.controlMiddleware(m))
}
func securityHeaders(next http.Handler)http.Handler{return http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){w.Header().Set("X-Content-Type-Options","nosniff");w.Header().Set("Cache-Control","no-store");w.Header().Set("Referrer-Policy","no-referrer");next.ServeHTTP(w,r)})}

func pageBounds(r *http.Request,total int)(int,int,error){
 limit:=50;offset:=0
 if raw:=r.URL.Query().Get("limit");raw!=""{v,e:=strconv.Atoi(raw);if e!=nil||v<1||v>200{return 0,0,errors.New("limit must be between 1 and 200")};limit=v}
 if raw:=r.URL.Query().Get("offset");raw!=""{v,e:=strconv.Atoi(raw);if e!=nil||v<0{return 0,0,errors.New("offset must be a non-negative integer")};offset=v}
 start:=offset;if start>total{start=total};end:=start+limit;if end>total{end=total};return start,end,nil
}
func filterTransactions(all []Transaction,accountID,typ string)[]Transaction{
 out:=make([]Transaction,0)
 for _,t:=range all{
  if typ!=""&&t.Type!=typ{continue}
  if accountID!=""{found:=false;for _,e:=range t.Entries{if e.AccountID==accountID{found=true;break}};if !found{continue}}
  out=append(out,t)
 }
 sort.Slice(out,func(i,j int)bool{return out[i].CreatedAt.After(out[j].CreatedAt)})
 return out
}
func(s *Server) transactions(w http.ResponseWriter,r *http.Request){
 if r.Method!="GET"{fail(w,405,"method not allowed");return}
 s.store.mu.RLock();defer s.store.mu.RUnlock()
 accountID:=r.URL.Query().Get("account_id");if accountID!=""{if _,ok:=s.store.accounts[accountID];!ok{fail(w,404,"account not found");return}}
 rows:=filterTransactions(s.store.transactions,accountID,r.URL.Query().Get("type"))
 start,end,err:=pageBounds(r,len(rows));if err!=nil{fail(w,400,err.Error());return}
 jsonOut(w,200,map[string]any{"transactions":rows[start:end],"count":len(rows),"limit":end-start,"offset":start})
}
func(s *Server) accountTransactions(w http.ResponseWriter,r *http.Request,accountID string){
 if r.Method!="GET"{fail(w,405,"method not allowed");return}
 s.store.mu.RLock();defer s.store.mu.RUnlock()
 if _,ok:=s.store.accounts[accountID];!ok{fail(w,404,"account not found");return}
 rows:=filterTransactions(s.store.transactions,accountID,r.URL.Query().Get("type"))
 start,end,err:=pageBounds(r,len(rows));if err!=nil{fail(w,400,err.Error());return}
 jsonOut(w,200,map[string]any{"account_id":accountID,"transactions":rows[start:end],"count":len(rows),"limit":end-start,"offset":start})
}

func(s *Server) health(w http.ResponseWriter,r *http.Request){if r.Method!="GET"{fail(w,405,"method not allowed");return};jsonOut(w,200,map[string]any{"status":"ok","service":"fincore","time":time.Now().UTC()})}
func(s *Server) accounts(w http.ResponseWriter,r *http.Request){switch r.Method{case "POST":
	var in struct{Name string `json:"name"`;Currency string `json:"currency"`;Kind string `json:"kind"`};if err:=decode(r,&in);err!=nil{fail(w,400,"invalid JSON: "+err.Error());return};in.Name=strings.TrimSpace(in.Name);in.Currency=strings.ToUpper(in.Currency);if in.Name==""||!validCurrency(in.Currency){fail(w,400,"name and a valid three-letter currency are required");return};if in.Kind==""{in.Kind="liability"};if in.Kind!="asset"&&in.Kind!="liability"&&in.Kind!="revenue"&&in.Kind!="expense"&&in.Kind!="equity"{fail(w,400,"unsupported account kind");return};side:="debit";if in.Kind=="liability"||in.Kind=="equity"||in.Kind=="revenue"{side="credit"};a:=Account{ID:id("acct"),Name:in.Name,Currency:in.Currency,Kind:in.Kind,NormalSide:side,CreatedAt:time.Now().UTC()};s.store.mu.Lock();defer s.store.mu.Unlock();if err:=s.store.append(Event{Kind:"account",Account:&a});err!=nil{fail(w,500,"could not persist account");return};jsonOut(w,201,a)
	case "GET":s.store.mu.RLock();defer s.store.mu.RUnlock();out:=make([]map[string]any,0,len(s.store.accounts));for _,a:=range s.store.accounts{out=append(out,map[string]any{"account":a,"balance_minor":s.store.balance(a.ID)})};sort.Slice(out,func(i,j int)bool{return out[i]["account"].(Account).CreatedAt.Before(out[j]["account"].(Account).CreatedAt)});jsonOut(w,200,map[string]any{"accounts":out})
	default:fail(w,405,"method not allowed")}}
func(s *Server) account(w http.ResponseWriter,r *http.Request){if r.Method!="GET"{fail(w,405,"method not allowed");return};id:=strings.TrimPrefix(r.URL.Path,"/accounts/");if strings.HasSuffix(id,"/anomalies"){s.anomalies(w,r,strings.TrimSuffix(id,"/anomalies"));return};if strings.HasSuffix(id,"/transactions"){s.accountTransactions(w,r,strings.TrimSuffix(id,"/transactions"));return};if id==""||strings.Contains(id,"/"){fail(w,404,"account not found");return};s.store.mu.RLock();defer s.store.mu.RUnlock();a,ok:=s.store.accounts[id];if !ok{fail(w,404,"account not found");return};jsonOut(w,200,map[string]any{"account":a,"balance_minor":s.store.balance(id)})}
func(s *Server) getAccount(id string,currency string)(Account,error){a,ok:=s.store.accounts[id];if !ok{return Account{},errors.New("account not found")};if a.Currency!=currency{return Account{},errors.New("account currency mismatch")};return a,nil}
func(s *Server) deposit(w http.ResponseWriter,r *http.Request){var in struct{AccountID string `json:"account_id"`;Amount int64 `json:"amount_minor"`;Description string `json:"description"`};if r.Method!="POST"{fail(w,405,"method not allowed");return};if e:=decode(r,&in);e!=nil{fail(w,400,"invalid JSON");return};s.store.mu.Lock();defer s.store.mu.Unlock();a,ok:=s.store.accounts[in.AccountID];if !ok{fail(w,404,"account not found");return};if a.Kind!="liability"{fail(w,422,"deposits require a wallet liability account");return};if in.Amount<=0{fail(w,400,"amount_minor must be positive");return};cash:="system:cash:"+a.Currency;entries:=[]Entry{{AccountID:cash,Currency:a.Currency,Debit:in.Amount},{AccountID:a.ID,Currency:a.Currency,Credit:in.Amount}};t,e:=s.store.post(r.Header.Get("Idempotency-Key"),"deposit",in.Description,a.Currency,in.Amount,entries);if e!=nil{fail(w,400,e.Error());return};jsonOut(w,201,t)}
func(s *Server) withdraw(w http.ResponseWriter,r *http.Request){var in struct{AccountID string `json:"account_id"`;Amount int64 `json:"amount_minor"`;Description string `json:"description"`};if r.Method!="POST"{fail(w,405,"method not allowed");return};if e:=decode(r,&in);e!=nil{fail(w,400,"invalid JSON");return};s.store.mu.Lock();defer s.store.mu.Unlock();if old,ok:=s.store.idempotency[r.Header.Get("Idempotency-Key")];ok{jsonOut(w,200,old);return};a,ok:=s.store.accounts[in.AccountID];if !ok{fail(w,404,"account not found");return};if a.Kind!="liability"||s.store.balance(a.ID)<in.Amount{fail(w,422,"insufficient balance or account is not a wallet liability");return};cash:="system:cash:"+a.Currency;t,e:=s.store.post(r.Header.Get("Idempotency-Key"),"withdrawal",in.Description,a.Currency,in.Amount,[]Entry{{AccountID:a.ID,Currency:a.Currency,Debit:in.Amount},{AccountID:cash,Currency:a.Currency,Credit:in.Amount}});if e!=nil{fail(w,400,e.Error());return};jsonOut(w,201,t)}
func(s *Server) transfer(w http.ResponseWriter,r *http.Request){var in struct{From string `json:"from_account_id"`;To string `json:"to_account_id"`;Amount int64 `json:"amount_minor"`;Description string `json:"description"`};if r.Method!="POST"{fail(w,405,"method not allowed");return};if e:=decode(r,&in);e!=nil{fail(w,400,"invalid JSON");return};s.store.mu.Lock();defer s.store.mu.Unlock();if old,ok:=s.store.idempotency[r.Header.Get("Idempotency-Key")];ok{jsonOut(w,200,old);return};a,ok:=s.store.accounts[in.From];if !ok{fail(w,404,"source account not found");return};b,ok:=s.store.accounts[in.To];if !ok{fail(w,404,"destination account not found");return};if a.Currency!=b.Currency||a.Kind!="liability"||b.Kind!="liability"{fail(w,422,"transfers require same-currency wallet liability accounts");return};if in.From==in.To||in.Amount<=0||s.store.balance(a.ID)<in.Amount{fail(w,422,"invalid transfer or insufficient balance");return};t,e:=s.store.post(r.Header.Get("Idempotency-Key"),"transfer",in.Description,a.Currency,in.Amount,[]Entry{{AccountID:a.ID,Currency:a.Currency,Debit:in.Amount},{AccountID:b.ID,Currency:b.Currency,Credit:in.Amount}});if e!=nil{fail(w,400,e.Error());return};jsonOut(w,201,t)}
func(s *Server) fxRates(w http.ResponseWriter,r *http.Request){if r.Method=="POST"{var in struct{Base string `json:"base"`;Quote string `json:"quote"`;Rate int64 `json:"rate_scaled_1e9"`};if e:=decode(r,&in);e!=nil{fail(w,400,"invalid JSON");return};in.Base=strings.ToUpper(in.Base);in.Quote=strings.ToUpper(in.Quote);if !validCurrency(in.Base)||!validCurrency(in.Quote)||in.Base==in.Quote||in.Rate<=0{fail(w,400,"valid distinct currencies and positive scaled rate required");return};s.store.mu.Lock();defer s.store.mu.Unlock();if e:=s.store.append(Event{Kind:"fx",FXBase:in.Base,FXQuote:in.Quote,FXRate:in.Rate});e!=nil{fail(w,500,"could not persist FX rate");return};jsonOut(w,201,in);return};if r.Method!="GET"{fail(w,405,"method not allowed");return};s.store.mu.RLock();defer s.store.mu.RUnlock();jsonOut(w,200,map[string]any{"rates":s.store.fx})}
func(s *Server) fxConvert(w http.ResponseWriter,r *http.Request){var in struct{From string `json:"from_account_id"`;To string `json:"to_account_id"`;Amount int64 `json:"amount_minor"`};if r.Method!="POST"{fail(w,405,"method not allowed");return};if e:=decode(r,&in);e!=nil{fail(w,400,"invalid JSON");return};s.store.mu.Lock();defer s.store.mu.Unlock();if old,ok:=s.store.idempotency[r.Header.Get("Idempotency-Key")];ok{jsonOut(w,200,old);return};a,ok:=s.store.accounts[in.From];if !ok{fail(w,404,"source account not found");return};b,ok:=s.store.accounts[in.To];if !ok{fail(w,404,"destination account not found");return};rate,ok:=s.store.fx[a.Currency+":"+b.Currency];if !ok{fail(w,422,"FX rate not found");return};if a.Kind!="liability"||b.Kind!="liability"||s.store.balance(a.ID)<in.Amount||in.Amount<=0{fail(w,422,"invalid FX accounts or insufficient balance");return};product:=new(big.Int).Mul(big.NewInt(in.Amount),big.NewInt(rate));product.Add(product,big.NewInt(500000000));product.Quo(product,big.NewInt(1000000000));if !product.IsInt64(){fail(w,422,"converted amount exceeds supported range");return};out:=product.Int64();if out<=0{fail(w,422,"converted amount rounds to zero");return};key:=r.Header.Get("Idempotency-Key");if key==""{fail(w,400,"Idempotency-Key header is required");return};if old,ok:=s.store.idempotency[key];ok{jsonOut(w,200,old);return};t:=Transaction{ID:id("txn"),Type:"fx_conversion",Reference:id("ref"),Description:"FX conversion "+a.Currency+" to "+b.Currency,Currency:a.Currency,Amount:in.Amount,Entries:[]Entry{{AccountID:a.ID,Currency:a.Currency,Debit:in.Amount},{AccountID:"system:fx:"+a.Currency,Currency:a.Currency,Credit:in.Amount},{AccountID:"system:fx:"+b.Currency,Currency:b.Currency,Debit:out},{AccountID:b.ID,Currency:b.Currency,Credit:out}},CreatedAt:time.Now().UTC()};if e:=s.store.append(Event{Kind:"transaction",Tx:&t,IdempotencyKey:key});e!=nil{fail(w,500,"could not persist conversion");return};jsonOut(w,201,map[string]any{"transaction":t,"converted_amount_minor":out,"rate_scaled_1e9":rate})}
func(s *Server) loanSchedule(w http.ResponseWriter,r *http.Request){var in struct{Principal int64 `json:"principal_minor"`;AnnualRateBPS int64 `json:"annual_rate_bps"`;Months int `json:"months"`};if r.Method!="POST"{fail(w,405,"method not allowed");return};if e:=decode(r,&in);e!=nil{fail(w,400,"invalid JSON");return};if in.Principal<=0||in.Months<1||in.Months>600||in.AnnualRateBPS<0||in.AnnualRateBPS>100000{fail(w,400,"invalid principal, rate or term");return};rate:=float64(in.AnnualRateBPS)/10000/12;payment:=float64(in.Principal)/float64(in.Months);if rate>0{payment=float64(in.Principal)*rate/(1-math.Pow(1+rate,-float64(in.Months)))};remaining:=float64(in.Principal);rows:=make([]map[string]int64,0,in.Months);for i:=1;i<=in.Months;i++{interest:=int64(math.Round(remaining*rate));principal:=int64(math.Round(payment))-interest;if i==in.Months||principal>int64(math.Round(remaining)){principal=int64(math.Round(remaining))};rows=append(rows,map[string]int64{"period":int64(i),"principal_minor":principal,"interest_minor":interest,"payment_minor":principal+interest});remaining-=float64(principal)};jsonOut(w,200,map[string]any{"schedule":rows,"monthly_payment_minor":int64(math.Round(payment))})}
func(s *Server) loanDisburse(w http.ResponseWriter,r *http.Request){var in struct{AccountID string `json:"account_id"`;Principal int64 `json:"principal_minor"`;AnnualRateBPS int64 `json:"annual_rate_bps"`;Months int `json:"months"`};if r.Method!="POST"{fail(w,405,"method not allowed");return};if e:=decode(r,&in);e!=nil{fail(w,400,"invalid JSON");return};s.store.mu.Lock();defer s.store.mu.Unlock();if old,ok:=s.store.idempotency[r.Header.Get("Idempotency-Key")];ok{jsonOut(w,200,old);return};a,ok:=s.store.accounts[in.AccountID];if !ok{fail(w,404,"account not found");return};if a.Kind!="liability"||in.Principal<=0||in.Months<1||in.Months>600||in.AnnualRateBPS<0||in.AnnualRateBPS>100000{fail(w,422,"invalid loan details or destination wallet");return};l:=Loan{ID:id("loan"),AccountID:a.ID,Principal:in.Principal,AnnualRateBPS:in.AnnualRateBPS,Months:in.Months,Outstanding:in.Principal,Status:"active",CreatedAt:time.Now().UTC()};key:=r.Header.Get("Idempotency-Key");if key==""{fail(w,400,"Idempotency-Key header is required");return};t:=Transaction{ID:id("txn"),Type:"loan_disbursement",Reference:l.ID,Description:"Loan disbursement",Currency:a.Currency,Amount:in.Principal,Entries:[]Entry{{AccountID:"system:loans:"+a.Currency,Currency:a.Currency,Debit:in.Principal},{AccountID:a.ID,Currency:a.Currency,Credit:in.Principal}},CreatedAt:time.Now().UTC()};if _,ok:=s.store.idempotency[key];ok{jsonOut(w,200,s.store.idempotency[key]);return};if e:=s.store.append(Event{Kind:"loan_disbursement",Tx:&t,Loan:&l,IdempotencyKey:key});e!=nil{fail(w,500,"could not persist loan disbursement");return};jsonOut(w,201,l)}
func (s *Server) loanAccrueInterest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost { fail(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	var in struct { LoanID string `json:"loan_id"`; Period string `json:"period"` }
	if err := decode(r, &in); err != nil { fail(w, http.StatusBadRequest, "invalid JSON"); return }
	period, err := time.Parse("2006-01", in.Period)
	if err != nil || period.Format("2006-01") != in.Period { fail(w, http.StatusBadRequest, "period must use YYYY-MM format"); return }
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" { fail(w, http.StatusBadRequest, "Idempotency-Key header is required"); return }
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if old, ok := s.store.idempotency[key]; ok { jsonOut(w, http.StatusOK, old); return }
	loan, ok := s.store.loans[in.LoanID]
	if !ok { fail(w, http.StatusNotFound, "loan not found"); return }
	if loan.Status != "active" { fail(w, http.StatusConflict, "only active loans can accrue interest"); return }
	if loan.LastAccrualPeriod != "" {
		last, _ := time.Parse("2006-01", loan.LastAccrualPeriod)
		if !period.After(last) { fail(w, http.StatusConflict, "interest period must be later than the last accrued period"); return }
		if period.Year() != last.AddDate(0, 1, 0).Year() || period.Month() != last.AddDate(0, 1, 0).Month() {
			fail(w, http.StatusConflict, "interest periods must be accrued in monthly sequence"); return
		}
	}
	interest, err := calculateMonthlyInterest(loan.Outstanding, loan.AnnualRateBPS)
	if err != nil { fail(w, http.StatusUnprocessableEntity, err.Error()); return }
	if interest <= 0 { fail(w, http.StatusUnprocessableEntity, "calculated interest is below one minor currency unit"); return }
	account := s.store.accounts[loan.AccountID]
	loan.InterestOutstanding += interest
	loan.LastAccrualPeriod = in.Period
	tx := Transaction{ID:id("txn"), Type:"loan_interest_accrual", Reference:loan.ID, Description:"Loan interest accrual "+in.Period, Currency:account.Currency, Amount:interest,
		Entries:[]Entry{{AccountID:"system:loan_interest_receivable:"+account.Currency, Currency:account.Currency, Debit:interest}, {AccountID:"system:interest_income:"+account.Currency, Currency:account.Currency, Credit:interest}}, CreatedAt:time.Now().UTC()}
	if err := s.store.append(Event{Kind:"loan_interest_accrual", Tx:&tx, Loan:&loan, IdempotencyKey:key}); err != nil { fail(w, http.StatusInternalServerError, "could not persist interest accrual"); return }
	jsonOut(w, http.StatusCreated, map[string]any{"loan":loan, "transaction":tx})
}

func calculateMonthlyInterest(principal, annualRateBPS int64) (int64, error) {
	if principal < 0 || annualRateBPS < 0 { return 0, errors.New("principal and annual rate must not be negative") }
	n := new(big.Int).Mul(big.NewInt(principal), big.NewInt(annualRateBPS))
	n.Add(n, big.NewInt(60000))
	n.Quo(n, big.NewInt(120000))
	if !n.IsInt64() { return 0, errors.New("calculated interest exceeds supported range") }
	return n.Int64(), nil
}

func allocateLoanRepayment(amount, principalOutstanding, interestOutstanding int64) (interestPaid, principalPaid int64, err error) {
	if amount <= 0 || principalOutstanding < 0 || interestOutstanding < 0 {
		return 0, 0, errors.New("repayment must be positive and outstanding balances must not be negative")
	}
	if amount > principalOutstanding && amount-principalOutstanding > interestOutstanding {
		return 0, 0, errors.New("repayment must not exceed total outstanding loan balance")
	}
	interestPaid = amount
	if interestPaid > interestOutstanding { interestPaid = interestOutstanding }
	principalPaid = amount - interestPaid
	return interestPaid, principalPaid, nil
}

func (s *Server) loanRepay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost { fail(w, http.StatusMethodNotAllowed, "method not allowed"); return }
	var in struct { LoanID string `json:"loan_id"`; Amount int64 `json:"amount_minor"` }
	if err := decode(r, &in); err != nil { fail(w, http.StatusBadRequest, "invalid JSON"); return }
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if key == "" { fail(w, http.StatusBadRequest, "Idempotency-Key header is required"); return }
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if old, ok := s.store.idempotency[key]; ok { jsonOut(w, http.StatusOK, old); return }
	loan, ok := s.store.loans[in.LoanID]
	if !ok { fail(w, http.StatusNotFound, "loan not found"); return }
	if loan.Status != "active" { fail(w, http.StatusConflict, "loan is not active"); return }
	interestPaid, principalPaid, err := allocateLoanRepayment(in.Amount, loan.Outstanding, loan.InterestOutstanding)
	if err != nil { fail(w, http.StatusUnprocessableEntity, err.Error()); return }
	account := s.store.accounts[loan.AccountID]
	entries := []Entry{{AccountID:loan.AccountID, Currency:account.Currency, Debit:in.Amount}}
	if interestPaid > 0 { entries = append(entries, Entry{AccountID:"system:loan_interest_receivable:"+account.Currency, Currency:account.Currency, Credit:interestPaid}) }
	if principalPaid > 0 { entries = append(entries, Entry{AccountID:"system:loans:"+account.Currency, Currency:account.Currency, Credit:principalPaid}) }
	loan.InterestOutstanding -= interestPaid
	loan.Outstanding -= principalPaid
	if loan.Outstanding == 0 && loan.InterestOutstanding == 0 { loan.Status = "repaid" }
	tx := Transaction{ID:id("txn"), Type:"loan_repayment", Reference:loan.ID, Description:"Loan repayment (interest first)", Currency:account.Currency, Amount:in.Amount, Entries:entries, CreatedAt:time.Now().UTC()}
	if err := s.store.append(Event{Kind:"loan_repayment", Tx:&tx, Loan:&loan, IdempotencyKey:key}); err != nil { fail(w, http.StatusInternalServerError, "could not persist loan repayment"); return }
	jsonOut(w, http.StatusCreated, map[string]any{"loan":loan, "transaction":tx, "interest_paid_minor":interestPaid, "principal_paid_minor":principalPaid})
}
func(s *Server) recon(w http.ResponseWriter,r *http.Request){if r.Method!="POST"{fail(w,405,"method not allowed");return};var in struct{Transactions []struct{Reference string `json:"reference"`;Amount int64 `json:"amount_minor"`;Currency string `json:"currency"`} `json:"transactions"`};if e:=decode(r,&in);e!=nil{fail(w,400,"invalid JSON");return};s.store.mu.RLock();defer s.store.mu.RUnlock();matched:=[]string{};unmatched:=[]any{};seen:=map[string]bool{};for _,x:=range in.Transactions{found:=false;for _,t:=range s.store.transactions{if t.Reference==x.Reference&&t.Amount==x.Amount&&t.Currency==x.Currency{found=true;matched=append(matched,x.Reference);break}};if !found||seen[x.Reference]{unmatched=append(unmatched,x)};seen[x.Reference]=true};jsonOut(w,200,map[string]any{"matched":matched,"unmatched":unmatched,"statement_count":len(in.Transactions)})}
func(s *Server) anomalies(w http.ResponseWriter,r *http.Request,accountID string){
 if accountID==""{fail(w,404,"account not found");return}
 threshold:=2.5;if raw:=r.URL.Query().Get("threshold");raw!=""{v,e:=strconv.ParseFloat(raw,64);if e!=nil||v<0{fail(w,400,"threshold must be a non-negative number");return};threshold=v}
 s.store.mu.RLock();defer s.store.mu.RUnlock();if _,ok:=s.store.accounts[accountID];!ok{fail(w,404,"account not found");return}
 amounts:=[]float64{};txs:=[]Transaction{};for _,t:=range s.store.transactions{for _,e:=range t.Entries{if e.AccountID==accountID{amounts=append(amounts,float64(t.Amount));txs=append(txs,t);break}}}
 if len(amounts)<3{jsonOut(w,200,map[string]any{"account_id":accountID,"sample_size":len(amounts),"anomalies":[]any{}});return}
 sorted:=append([]float64(nil),amounts...);sort.Float64s(sorted);medValue:=median(sorted);dev:=make([]float64,len(amounts));for i,v:=range amounts{dev[i]=math.Abs(v-medValue)};sort.Float64s(dev);mad:=median(dev);out:=[]Transaction{};for i,v:=range amounts{score:=0.0;if mad==0{if v!=medValue{score=1e300}}else{score=0.6745*math.Abs(v-medValue)/mad};if score>=threshold{out=append(out,txs[i])}}
 jsonOut(w,200,map[string]any{"account_id":accountID,"sample_size":len(amounts),"median_minor":medValue,"mad_minor":mad,"threshold":threshold,"anomalies":out})
}
func median(sorted []float64)float64{n:=len(sorted);if n==0{return 0};if n%2==1{return sorted[n/2]};return (sorted[n/2-1]+sorted[n/2])/2}
func(s *Server) trial(w http.ResponseWriter,r *http.Request){if r.Method!="GET"{fail(w,405,"method not allowed");return};s.store.mu.RLock();defer s.store.mu.RUnlock();rows:=[]map[string]any{};totD,totC:=map[string]int64{},map[string]int64{};for _,t:=range s.store.transactions{for _,e:=range t.Entries{totD[e.Currency]+=e.Debit;totC[e.Currency]+=e.Credit}};for c,d:=range totD{rows=append(rows,map[string]any{"currency":c,"debits_minor":d,"credits_minor":totC[c],"balanced":d==totC[c]})};jsonOut(w,200,map[string]any{"currencies":rows})}
func(s *Server) stats(w http.ResponseWriter,r *http.Request){if r.Method!="GET"{fail(w,405,"method not allowed");return};s.store.mu.RLock();defer s.store.mu.RUnlock();jsonOut(w,200,map[string]any{"accounts":len(s.store.accounts),"transactions":len(s.store.transactions),"loans":len(s.store.loans),"uptime_seconds":int64(time.Since(s.store.started).Seconds()),"journal":"append-only event store","persistence":map[bool]string{true:"PostgreSQL JSONB event log",false:"fsync JSONL journal"}[s.store.db!=nil]})}
func(s *Server) snapshot(w http.ResponseWriter,r *http.Request){if r.Method!="POST"{fail(w,405,"method not allowed");return};jsonOut(w,200,map[string]any{"status":"not_required","message":"The append-only journal is the source of truth; snapshots are intentionally disabled in this build."})}
func main(){
	addr:=env("FINCORE_ADDR",":8080");journal:=env("FINCORE_JOURNAL","fincore.journal");raw:=env("FINCORE_API_KEYS","");insecure:=env("FINCORE_INSECURE","0")=="1";keys:=map[string]bool{}
	for _,part:=range strings.Split(raw,","){part=strings.TrimSpace(part);if part==""{continue};ro:=strings.HasSuffix(part,":ro");key:=strings.TrimSuffix(part,":ro");if len(key)<16{log.Fatal("FINCORE_API_KEYS entries must be at least 16 characters")};keys[key]=ro}
	if len(keys)==0&&!insecure{log.Fatal("set FINCORE_API_KEYS (16+ characters; append :ro for read-only) or explicitly set FINCORE_INSECURE=1")}
	var st *Store;var err error;dsn:=os.Getenv("DATABASE_URL");if dsn==""&&os.Getenv("FINCORE_REQUIRE_DATABASE")=="1"{log.Fatal("DATABASE_URL is required when FINCORE_REQUIRE_DATABASE=1")};if dsn!=""{st,err=openPostgresStore(dsn)}else{st,err=openStore(journal)};if err!=nil{log.Fatal(err)};defer st.close()
	server:=&Server{store:st,keys:keys,insecure:insecure}
	if os.Getenv("FINCORE_WEBHOOK_ENCRYPTION_KEY")!="" { go server.runWebhookDispatcher(context.Background(),30*time.Second) }
	srv:=&http.Server{Addr:addr,Handler:server.handler(),ReadHeaderTimeout:5*time.Second,ReadTimeout:15*time.Second,WriteTimeout:30*time.Second,IdleTimeout:60*time.Second}
	backend:="JSONL journal";if st.db!=nil{backend="PostgreSQL"};log.Printf("FinCore listening on %s; backend=%s; auth=%t",addr,backend,!insecure)
	log.Fatal(srv.ListenAndServe())
}
func env(k,d string)string{if v:=os.Getenv(k);v!=""{return v};return d}
