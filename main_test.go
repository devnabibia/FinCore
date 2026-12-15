package main

import (
 "net/http/httptest"
 "os"
 "path/filepath"
 "strings"
 "testing"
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
