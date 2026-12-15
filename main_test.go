package main

import (
 "database/sql"
 "net/http/httptest"
 "os"
 "path/filepath"
 "strings"
 "testing"
 "time"
)

func TestJournalRecoveryAndBalances(t *testing.T) {
 path:=filepath.Join(t.TempDir(),"ledger.jsonl")
 s,err:=openStore(path);if err!=nil{t.Fatal(err)}
 a:=Account{ID:"wallet_1",Name:"Wallet",Currency:"KES",Kind:"liability",NormalSide:"credit"}
 if err=s.append(Event{Kind:"account",Account:&a});err!=nil{t.Fatal(err)}
 tx,err:=s.post("deposit-1","deposit","test","KES",12550,[]Entry{{AccountID:"system:cash:KES",Currency:"KES",Debit:12550},{AccountID:a.ID,Currency:"KES",Credit:12550}})
 if err!=nil{t.Fatal(err)}
 if got:=s.balance(a.ID);got!=12550{t.Fatalf("balance=%d want 12550",got)}
 s.file.Close()
 s2,err:=openStore(path);if err!=nil{t.Fatal(err)};defer s2.file.Close()
 if got:=s2.balance(a.ID);got!=12550{t.Fatalf("recovered balance=%d want 12550",got)}
 replay,err:=s2.post("deposit-1","deposit","duplicate","KES",12550,tx.Entries)
 if err!=nil{t.Fatal(err)}
 if replay.ID!=tx.ID{t.Fatal("idempotency did not return original transaction")}
 if len(s2.transactions)!=1{t.Fatalf("transactions=%d want 1",len(s2.transactions))}
}
func TestPostRejectsUnbalancedAndMissingIdempotency(t *testing.T){
 s,err:=openStore(filepath.Join(t.TempDir(),"ledger.jsonl"));if err!=nil{t.Fatal(err)};defer s.file.Close()
 _,err=s.post("x","transfer","","KES",100,[]Entry{{AccountID:"a",Currency:"KES",Debit:100}})
 if err==nil||!strings.Contains(err.Error(),"unbalanced"){t.Fatalf("expected unbalanced error, got %v",err)}
 _,err=s.post("","transfer","","KES",100,[]Entry{{AccountID:"a",Currency:"KES",Debit:100},{AccountID:"b",Currency:"KES",Credit:100}})
 if err==nil{t.Fatal("expected missing idempotency key error")}
}
func TestHealthIsPublicAndReadOnlyKeyBlocksWrites(t *testing.T){
 s,err:=openStore(filepath.Join(t.TempDir(),"ledger.jsonl"));if err!=nil{t.Fatal(err)};defer s.file.Close()
 h:=(&Server{store:s,keys:map[string]bool{"readonly-secret-key":true}}).handler()
 rr:=httptest.NewRecorder();h.ServeHTTP(rr,httptest.NewRequest("GET","/health",nil));if rr.Code!=200{t.Fatalf("health status=%d",rr.Code)}
 req:=httptest.NewRequest("POST","/accounts",nil);req.Header.Set("Authorization","Bearer readonly-secret-key")
 rr=httptest.NewRecorder();h.ServeHTTP(rr,req);if rr.Code!=403{t.Fatalf("read-only write status=%d",rr.Code)}
}
func TestOpenStoreRejectsCorruptJournal(t *testing.T){
 p:=filepath.Join(t.TempDir(),"broken.jsonl");if err:=os.WriteFile(p,[]byte("{bad json}\n"),0600);err!=nil{t.Fatal(err)}
 if _,err:=openStore(p);err==nil{t.Fatal("expected corrupt journal error")}
}

func TestFXRateAndLoanEventsRecoverAtomically(t *testing.T) {
 path:=filepath.Join(t.TempDir(),"events.jsonl")
 s,err:=openStore(path);if err!=nil{t.Fatal(err)}
 if err=s.append(Event{Kind:"fx",FXBase:"KES",FXQuote:"USD",FXRate:12500000});err!=nil{t.Fatal(err)}
 loan:=Loan{ID:"loan_1",AccountID:"wallet_1",Principal:10000,Outstanding:10000,Status:"active"}
 tx:=Transaction{ID:"txn_1",Type:"loan_disbursement",Currency:"KES",Amount:10000,Entries:[]Entry{{AccountID:"system:loans:KES",Currency:"KES",Debit:10000},{AccountID:"wallet_1",Currency:"KES",Credit:10000}}}
 if err=s.append(Event{Kind:"loan_disbursement",Tx:&tx,Loan:&loan,IdempotencyKey:"loan-key-123"});err!=nil{t.Fatal(err)}
 s.file.Close()
 recovered,err:=openStore(path);if err!=nil{t.Fatal(err)};defer recovered.file.Close()
 if recovered.fx["KES:USD"]!=12500000{t.Fatal("FX rate was not recovered")}
 if _,ok:=recovered.loans[loan.ID];!ok{t.Fatal("loan record was not recovered")}
 if got:=recovered.idempotency["loan-key-123"].ID;got!=tx.ID{t.Fatalf("transaction id=%s want %s",got,tx.ID)}
}

func TestTransactionHistoryAndAccountStatement(t *testing.T) {
 path:=filepath.Join(t.TempDir(),"history.jsonl")
 st,err:=openStore(path);if err!=nil{t.Fatal(err)};defer st.file.Close()
 a:=Account{ID:"wallet_a",Name:"A",Currency:"KES",Kind:"liability",NormalSide:"credit"}
 b:=Account{ID:"wallet_b",Name:"B",Currency:"KES",Kind:"liability",NormalSide:"credit"}
 if err=st.append(Event{Kind:"account",Account:&a});err!=nil{t.Fatal(err)}
 if err=st.append(Event{Kind:"account",Account:&b});err!=nil{t.Fatal(err)}
 _,err=st.post("hist-1","deposit","first","KES",100,[]Entry{{AccountID:"system:cash:KES",Currency:"KES",Debit:100},{AccountID:a.ID,Currency:"KES",Credit:100}})
 if err!=nil{t.Fatal(err)}
 _,err=st.post("hist-2","transfer","second","KES",40,[]Entry{{AccountID:a.ID,Currency:"KES",Debit:40},{AccountID:b.ID,Currency:"KES",Credit:40}})
 if err!=nil{t.Fatal(err)}
 h:=(&Server{store:st,insecure:true}).handler()
 req:=httptest.NewRequest("GET","/transactions?limit=1",nil);rr:=httptest.NewRecorder();h.ServeHTTP(rr,req)
 if rr.Code!=200||!strings.Contains(rr.Body.String(),"\"count\":2")||!strings.Contains(rr.Body.String(),"\"limit\":1"){t.Fatalf("unexpected transaction page: %d %s",rr.Code,rr.Body.String())}
 req=httptest.NewRequest("GET","/accounts/wallet_a/transactions",nil);rr=httptest.NewRecorder();h.ServeHTTP(rr,req)
 if rr.Code!=200||!strings.Contains(rr.Body.String(),"\"account_id\":\"wallet_a\"")||!strings.Contains(rr.Body.String(),"\"count\":2"){t.Fatalf("unexpected account statement: %d %s",rr.Code,rr.Body.String())}
 req=httptest.NewRequest("GET","/transactions?limit=999",nil);rr=httptest.NewRecorder();h.ServeHTTP(rr,req)
 if rr.Code!=400{t.Fatalf("invalid page limit status=%d",rr.Code)}
}

func TestPostgresEventStoreRecoveryAndSingleWriter(t *testing.T) {
 dsn:=os.Getenv("FINCORE_TEST_DATABASE_URL")
 if dsn==""{t.Skip("FINCORE_TEST_DATABASE_URL is not configured")}
 db,err:=sql.Open("pgx",dsn);if err!=nil{t.Fatal(err)}
 if _,err=db.Exec("DROP SCHEMA IF EXISTS fincore CASCADE");err!=nil{db.Close();t.Fatal(err)}
 db.Close()
 st,err:=openPostgresStore(dsn);if err!=nil{t.Fatal(err)}
 var rlsEnabled bool
 if err=st.db.QueryRow("SELECT relrowsecurity FROM pg_class WHERE oid='fincore.fincore_events'::regclass").Scan(&rlsEnabled);err!=nil{st.close();t.Fatal(err)}
 if !rlsEnabled{st.close();t.Fatal("expected row-level security on fincore_events")}
 a:=Account{ID:"pg_wallet",Name:"Postgres wallet",Currency:"KES",Kind:"liability",NormalSide:"credit",CreatedAt:time.Now().UTC()}
 if err=st.append(Event{Kind:"account",Account:&a});err!=nil{st.close();t.Fatal(err)}
 tx,err:=st.post("pg-deposit-1","deposit","integration","KES",500,[]Entry{{AccountID:"system:cash:KES",Currency:"KES",Debit:500},{AccountID:a.ID,Currency:"KES",Credit:500}})
 if err!=nil{st.close();t.Fatal(err)}
 if got:=st.balance(a.ID);got!=500{st.close();t.Fatalf("balance=%d want 500",got)}
 if _,err=openPostgresStore(dsn);err==nil{st.close();t.Fatal("expected second writer to be rejected")}
 if err=st.close();err!=nil{t.Fatal(err)}
 recovered,err:=openPostgresStore(dsn);if err!=nil{t.Fatal(err)};defer recovered.close()
 if got:=recovered.balance(a.ID);got!=500{t.Fatalf("recovered balance=%d want 500",got)}
 if got:=recovered.idempotency["pg-deposit-1"].ID;got!=tx.ID{t.Fatalf("recovered idempotency transaction=%s want %s",got,tx.ID)}
}
