//go:build linux

package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func allocationCounterTestIdentity() NftQuotaAllocationIdentity {
	return NftQuotaAllocationIdentity{
		ReservationToken:"counter-reservation", SessionKey:"counter-session",
		OwnerVersion:3, Protocol:"l2tp", GroupID:12, MatchIP:"10.55.0.4",
	}
}

func allocationCounterListing(names map[string]bool) []byte {
	var entries []string
	for name, present := range names {
		if present { entries=append(entries,fmt.Sprintf(`{"counter":{"family":"ip","table":"vpn","name":%q,"packets":0,"bytes":0}}`,name)) }
	}
	return []byte(`{"nftables":[`+strings.Join(entries,",")+`]}`)
}

func TestNftQuotaAllocationCounterNamesBindImmutableIdentity(t *testing.T) {
	base:=allocationCounterTestIdentity()
	names,err:=NftQuotaAllocationCounterNamesFor(base)
	if err!=nil {t.Fatal(err)}
	if names.Up==""||names.Down==""||names.Up==names.Down {t.Fatalf("invalid names: %+v",names)}
	changed:=base;changed.SessionKey="different-session"
	other,err:=NftQuotaAllocationCounterNamesFor(changed)
	if err!=nil {t.Fatal(err)}
	if names==other {t.Fatal("different allocation identities reused counters")}
	if strings.Contains(names.Up,base.SessionKey)||strings.Contains(names.Down,base.ReservationToken) {t.Fatal("counter name leaks raw identity")}
}

func TestInspectNftQuotaAllocationCounterFailsClosed(t *testing.T) {
	tests:=[]struct{name string;raw []byte;want nftQuotaAllocationCounterState;wantErr bool}{
		{"present",[]byte(`{"nftables":[{"counter":{"family":"ip","table":"vpn","name":"wanted"}}]}`),nftQuotaAllocationCounterPresent,false},
		{"absent",[]byte(`{"nftables":[]}`),nftQuotaAllocationCounterAbsent,false},
		{"malformed",[]byte(`{"nftables":[`),nftQuotaAllocationCounterUnknown,true},
		{"wrong table",[]byte(`{"nftables":[{"counter":{"family":"ip","table":"other","name":"wanted"}}]}`),nftQuotaAllocationCounterUnknown,true},
		{"duplicate",[]byte(`{"nftables":[{"counter":{"family":"ip","table":"vpn","name":"wanted"}},{"counter":{"family":"ip","table":"vpn","name":"wanted"}}]}`),nftQuotaAllocationCounterUnknown,true},
	}
	for _,tc:=range tests{t.Run(tc.name,func(t *testing.T){
		got,err:=inspectNftQuotaAllocationCounter(tc.raw,"wanted")
		if got!=tc.want {t.Fatalf("state=%q want %q",got,tc.want)}
		if (err!=nil)!=tc.wantErr {t.Fatalf("err=%v wantErr=%v",err,tc.wantErr)}
	})}
}

func TestNftQuotaAllocationCounterManagerEnsureIsIdempotent(t *testing.T) {
	present:=map[string]bool{}
	adds:=map[string]int{}
	run:=func(_ context.Context,args ...string)([]byte,error){
		if len(args)>0&&args[0]=="-j" {return allocationCounterListing(present),nil}
		if len(args)==5&&args[0]=="add"&&args[1]=="counter" {
			name:=args[4];adds[name]++;present[name]=true;return nil,nil
		}
		return nil,fmt.Errorf("unexpected nft args: %v",args)
	}
	manager:=&NftQuotaAllocationCounterManager{run:run,lockPath:t.TempDir()+"/quota.lock"}
	first,err:=manager.Ensure(context.Background(),allocationCounterTestIdentity());if err!=nil{t.Fatal(err)}
	second,err:=manager.Ensure(context.Background(),allocationCounterTestIdentity());if err!=nil{t.Fatal(err)}
	if first!=second {t.Fatalf("names changed: %+v %+v",first,second)}
	if adds[first.Up]!=1||adds[first.Down]!=1 {t.Fatalf("counter adds=%v; want one create per direction",adds)}
}

func TestNftQuotaAllocationCounterManagerRetriesPartialCreation(t *testing.T) {
	present:=map[string]bool{}
	failDown:=true
	run:=func(_ context.Context,args ...string)([]byte,error){
		if len(args)>0&&args[0]=="-j" {return allocationCounterListing(present),nil}
		if len(args)==5&&args[0]=="add"&&args[1]=="counter" {
			name:=args[4]
			if strings.HasSuffix(name,"_down")&&failDown {failDown=false;return []byte("transient"),errors.New("add failed")}
			present[name]=true;return nil,nil
		}
		return nil,fmt.Errorf("unexpected nft args: %v",args)
	}
	manager:=&NftQuotaAllocationCounterManager{run:run,lockPath:t.TempDir()+"/quota.lock"}
	if _,err:=manager.Ensure(context.Background(),allocationCounterTestIdentity());err==nil{t.Fatal("expected second counter create failure")}
	names,err:=NftQuotaAllocationCounterNamesFor(allocationCounterTestIdentity());if err!=nil{t.Fatal(err)}
	if !present[names.Up]||present[names.Down]{t.Fatalf("unexpected partial state: %v",present)}
	if _,err:=manager.Ensure(context.Background(),allocationCounterTestIdentity());err!=nil{t.Fatalf("retry failed: %v",err)}
	if !present[names.Up]||!present[names.Down]{t.Fatalf("retry did not converge: %v",present)}
}

func TestNftQuotaAllocationCounterManagerVerifiesUncertainCreate(t *testing.T) {
	present:=map[string]bool{}
	run:=func(_ context.Context,args ...string)([]byte,error){
		if len(args)>0&&args[0]=="-j" {return allocationCounterListing(present),nil}
		if len(args)==5&&args[0]=="add"&&args[1]=="counter" {
			present[args[4]]=true
			return []byte("response lost"),errors.New("simulated lost response")
		}
		return nil,errors.New("unexpected command")
	}
	manager:=&NftQuotaAllocationCounterManager{run:run,lockPath:t.TempDir()+"/quota.lock"}
	if _,err:=manager.Ensure(context.Background(),allocationCounterTestIdentity());err!=nil{t.Fatalf("verified uncertain create should converge: %v",err)}
}

func TestNftQuotaAllocationCounterManagerDoesNotCreateOnAmbiguousListing(t *testing.T) {
	calls:=0
	manager:=&NftQuotaAllocationCounterManager{
		lockPath:t.TempDir()+"/quota.lock",
		run:func(_ context.Context,args ...string)([]byte,error){calls++;return []byte(`{"nftables":[`),nil},
	}
	if _,err:=manager.Ensure(context.Background(),allocationCounterTestIdentity());err==nil{t.Fatal("malformed listing accepted")}
	if calls!=1{t.Fatalf("runner calls=%d want one read-only inspection",calls)}
}
