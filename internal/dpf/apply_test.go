// SPDX-License-Identifier: Apache-2.0

package dpf_test

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/iij/cert-manager-iij-dpf-webhook/internal/challenge"
	"github.com/iij/cert-manager-iij-dpf-webhook/internal/dnsname"
	"github.com/iij/cert-manager-iij-dpf-webhook/internal/dpf"
	"github.com/iij/cert-manager-iij-dpf-webhook/internal/dpf/dpftest"
)

const (
	testZone  = "example.jp."
	testFQDN  = "_acme-challenge.example.jp."
	testOwner = "cluster-a"
)

func i32(v int32) *int32 { return &v }

// applyZone は本サービスと無関係なレコードを含むゾーンを返す。
func applyZone() *dpftest.Zone {
	z := dpftest.StandardZone("zone0000000001", testZone)
	z.Records = append(z.Records,
		// TTL が null、ラベル付き、コメント付きの無関係なレコード。
		&dpftest.Record{Name: "www.example.jp.", Rrtype: "A", Rdata: []string{"192.0.2.1"},
			Labels: map[string]string{"team": "web"}, Description: "web server"},
		&dpftest.Record{Name: "mail.example.jp.", TTL: i32(600), Rrtype: "MX", Rdata: []string{"10 mx.example.jp."}},
		// 対象名の TXT 以外の種別。
		&dpftest.Record{Name: testFQDN, TTL: i32(300), Rrtype: "CAA", Rdata: []string{`0 issue "letsencrypt.org"`}},
	)
	return z
}

func target() (dpf.Zone, dnsname.Name) {
	return dpf.Zone{ID: "zone0000000001", Name: dnsname.MustParse(testZone)}, dnsname.MustParse(testFQDN)
}

func opts() dpf.ApplyOptions {
	return dpf.ApplyOptions{Owner: testOwner, LockTTL: dpf.DefaultLockTTL, LockWait: dpf.DefaultLockWait}
}

func noRecheck() error { return nil }

func presentPlan(key string) dpf.Planner {
	return func(cur *challenge.Record) (challenge.Result, error) {
		return challenge.Plan(cur, challenge.Request{Action: challenge.Present, Key: key,
			Now: time.Now(), Grace: time.Hour, Threshold: 30 * time.Minute})
	}
}

// snapshot は対象名の TXT 以外のレコードを比較できる形にする。
func snapshot(z *dpftest.Zone) map[string]dpftest.Record {
	out := map[string]dpftest.Record{}
	for _, r := range z.Records {
		if r.Name == testFQDN && r.Rrtype == "TXT" {
			continue
		}
		c := *r
		c.ID = ""
		out[r.Name+"/"+r.Rrtype] = c
	}
	return out
}

// FR-055 / FR-056: 対象以外のレコードを変えず、SOA と Zone Apex の NS を取り込まない。
func TestApplyKeepsOtherRecords(t *testing.T) {
	srv := dpftest.New(t, applyZone())
	c := newClient(t, srv)
	srv.Lock()
	before := snapshot(srv.Zone("zone0000000001"))
	srv.Unlock()

	zone, fqdn := target()
	applied, err := c.Apply(context.Background(), zone, fqdn, opts(), noRecheck, presentPlan("KEY"))
	if err != nil || !applied {
		t.Fatalf("Apply = %v, %v", applied, err)
	}

	srv.Lock()
	defer srv.Unlock()
	if srv.Atomics != 1 {
		t.Fatalf("Atomics = %d", srv.Atomics)
	}
	if got := snapshot(srv.Zone("zone0000000001")); !reflect.DeepEqual(got, before) {
		t.Errorf("other records changed:\n got  %+v\n want %+v", got, before)
	}
	req := srv.LastAtomic
	if req.OverwriteSoa == nil || *req.OverwriteSoa || req.OverwriteZoneApexNs == nil || *req.OverwriteZoneApexNs {
		t.Errorf("overwrite flags must be false: %v %v", req.OverwriteSoa, req.OverwriteZoneApexNs)
	}
	txt := srv.Zone("zone0000000001").Find(testFQDN, "TXT")
	if txt == nil || !reflect.DeepEqual(txt.Rdata, []string{`"KEY"`}) {
		t.Fatalf("challenge record = %+v", txt)
	}
	// FR-032: 新規作成時のみ TTL を定める。
	if txt.TTL == nil || *txt.TTL != dpf.ChallengeTTL {
		t.Errorf("TTL = %v, want %d", txt.TTL, dpf.ChallengeTTL)
	}
	if txt.Labels[challenge.LabelKey(challenge.TargetID("KEY"))] == "" {
		t.Errorf("expiry label missing: %v", txt.Labels)
	}
	// FR-064: 反映の Description。
	if req.Description == nil || *req.Description != "by cert-manager("+testOwner+")" {
		t.Errorf("Description = %v", req.Description)
	}
}

// FR-032: 既存のレコードに追記する場合、TTL とコメントを変更しない。
func TestApplyAppendKeepsTTL(t *testing.T) {
	z := applyZone()
	z.Records = append(z.Records, &dpftest.Record{Name: testFQDN, TTL: i32(300), Rrtype: "TXT",
		Rdata: []string{`"other"`}, Labels: map[string]string{"foreign": "x"}, Description: "keep"})
	srv := dpftest.New(t, z)
	c := newClient(t, srv)
	zone, fqdn := target()
	if _, err := c.Apply(context.Background(), zone, fqdn, opts(), noRecheck, presentPlan("KEY")); err != nil {
		t.Fatal(err)
	}
	srv.Lock()
	defer srv.Unlock()
	txt := srv.Zone("zone0000000001").Find(testFQDN, "TXT")
	if txt.TTL == nil || *txt.TTL != 300 || txt.Description != "keep" || txt.Labels["foreign"] != "x" {
		t.Fatalf("record = %+v", txt)
	}
	if !reflect.DeepEqual(txt.Rdata, []string{`"other"`, `"KEY"`}) {
		t.Errorf("Rdata = %v", txt.Rdata)
	}
}

// FR-035: RDATA が空になる計画ではレコードごと削除する。
func TestApplyDeletesRecord(t *testing.T) {
	z := applyZone()
	z.Records = append(z.Records, &dpftest.Record{Name: testFQDN, Rrtype: "TXT", Rdata: []string{`"OLD"`},
		Labels: map[string]string{challenge.LabelKey(challenge.TargetID("OLD")): "1"}})
	srv := dpftest.New(t, z)
	c := newClient(t, srv)
	zone, fqdn := target()
	plan := func(cur *challenge.Record) (challenge.Result, error) {
		return challenge.Plan(cur, challenge.Request{Action: challenge.CleanUp, Key: "NEW",
			Now: time.Now(), Grace: time.Hour, Threshold: 30 * time.Minute})
	}
	if _, err := c.Apply(context.Background(), zone, fqdn, opts(), noRecheck, plan); err != nil {
		t.Fatal(err)
	}
	srv.Lock()
	defer srv.Unlock()
	if srv.Zone("zone0000000001").Find(testFQDN, "TXT") != nil {
		t.Fatalf("challenge record remains")
	}
	if srv.Zone("zone0000000001").Find(testFQDN, "CAA") == nil {
		t.Fatalf("non-TXT record at the same name was removed")
	}
}

// FR-084a: 排他の内側で読んだ結果、変更が不要なら反映しない。
func TestApplySkipsWhenNoChange(t *testing.T) {
	srv := dpftest.New(t, applyZone())
	c := newClient(t, srv)
	zone, fqdn := target()
	var seen *challenge.Record
	plan := func(cur *challenge.Record) (challenge.Result, error) {
		seen = cur
		return challenge.Result{Changed: false, Record: cur}, nil
	}
	applied, err := c.Apply(context.Background(), zone, fqdn, opts(), noRecheck, plan)
	if err != nil || applied {
		t.Fatalf("Apply = %v, %v", applied, err)
	}
	if seen != nil {
		t.Errorf("planner saw %+v for an absent record", seen)
	}
	srv.Lock()
	defer srv.Unlock()
	if srv.Atomics != 0 {
		t.Fatalf("atomic changes were sent: %d", srv.Atomics)
	}
	// 排他は取得・解放された (既定の排他を用いている。D-16)。
	if _, ok := srv.Zone("zone0000000001").Labels["lock.dpf-go"]; !ok {
		t.Errorf("lock label was not written: %v", srv.Zone("zone0000000001").Labels)
	}
}

// 打ち切られた context では反映しない。
func TestApplyCanceledContext(t *testing.T) {
	srv := dpftest.New(t, applyZone())
	c := newClient(t, srv)
	zone, fqdn := target()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Apply(ctx, zone, fqdn, opts(), noRecheck, presentPlan("KEY"))
	if !errors.Is(err, dpf.ErrDeadline) {
		t.Fatalf("err = %v, want ErrDeadline", err)
	}
	srv.Lock()
	defer srv.Unlock()
	if srv.Atomics != 0 {
		t.Fatalf("atomic changes were sent after cancel")
	}
}

// FR-059: 反映の後に解放だけが失敗した場合も失敗として返す。
func TestApplyReleaseFailure(t *testing.T) {
	srv := dpftest.New(t, applyZone())
	srv.FailLabelPutAfterAtomic = true
	c := newClient(t, srv)
	zone, fqdn := target()
	_, err := c.Apply(context.Background(), zone, fqdn, opts(), noRecheck, presentPlan("KEY"))
	if err == nil {
		t.Fatal("release failure was not reported")
	}
	srv.Lock()
	defer srv.Unlock()
	if srv.Atomics != 1 {
		t.Fatalf("Atomics = %d", srv.Atomics)
	}
}

// FR-018: 書き込む直前に domainFilters を再判定し、不許可なら書き込まない。
func TestApplyRechecksFilter(t *testing.T) {
	srv := dpftest.New(t, applyZone())
	c := newClient(t, srv)
	zone, fqdn := target()
	denied := errors.New("denied")
	_, err := c.Apply(context.Background(), zone, fqdn, opts(), func() error { return denied }, presentPlan("KEY"))
	if !errors.Is(err, denied) {
		t.Fatalf("err = %v", err)
	}
	srv.Lock()
	defer srv.Unlock()
	if srv.Atomics != 0 {
		t.Fatalf("atomic changes were sent despite the recheck failure")
	}
}

// 計画の失敗 (ラベルの上限など) は反映せずに返す。
func TestApplyPlanError(t *testing.T) {
	srv := dpftest.New(t, applyZone())
	c := newClient(t, srv)
	zone, fqdn := target()
	_, err := c.Apply(context.Background(), zone, fqdn, opts(), noRecheck,
		func(*challenge.Record) (challenge.Result, error) { return challenge.Result{}, challenge.ErrLabelLimit })
	if !errors.Is(err, challenge.ErrLabelLimit) {
		t.Fatalf("err = %v", err)
	}
}

// D-15 / D-24: 排他の保持者はロックオーナーに取得ごとの接尾辞を付けたもの、保持期間は 2 分 (既定)。
func TestApplyLockConfiguration(t *testing.T) {
	srv := dpftest.New(t, applyZone())
	var lockValue string
	srv.BeforeAtomic = func(s *dpftest.Server) { lockValue = s.Zone("zone0000000001").Labels["lock.dpf-go"] }
	c := newClient(t, srv)
	zone, fqdn := target()
	start := time.Now()
	if _, err := c.Apply(context.Background(), zone, fqdn, opts(), noRecheck, presentPlan("KEY")); err != nil {
		t.Fatal(err)
	}
	owner, deadline, ok := parseLock(lockValue)
	if !ok || !holderPattern.MatchString(owner) {
		t.Fatalf("lock value = %q, want %s-<8 hex digits>-<deadline>", lockValue, testOwner)
	}
	ttl := time.Unix(deadline, 0).Sub(start)
	if ttl < dpf.DefaultLockTTL-5*time.Second || ttl > dpf.DefaultLockTTL+5*time.Second {
		t.Errorf("lock TTL = %v, want about %v", ttl, dpf.DefaultLockTTL)
	}
}

// holderPattern はロックの保持者の形式である (FR-048a)。
var holderPattern = regexp.MustCompile(`^` + testOwner + `-[0-9a-f]{8}$`)

// FR-048a / D-24: 保持者は取得ごとに異なる。
func TestApplyLockHolderUniquePerAcquisition(t *testing.T) {
	srv := dpftest.New(t, applyZone())
	var holders []string
	srv.BeforeAtomic = func(s *dpftest.Server) {
		owner, _, _ := parseLock(s.Zone("zone0000000001").Labels["lock.dpf-go"])
		holders = append(holders, owner)
	}
	c := newClient(t, srv)
	zone, fqdn := target()
	for _, key := range []string{"KEY1", "KEY2"} {
		if _, err := c.Apply(context.Background(), zone, fqdn, opts(), noRecheck, presentPlan(key)); err != nil {
			t.Fatal(err)
		}
	}
	if len(holders) != 2 || holders[0] == holders[1] {
		t.Fatalf("holders = %q, want two distinct values", holders)
	}
}

// FR-048a / D-24: 同じロックオーナーの並行する反映が、互いの変更を消さない。
func TestApplyConcurrentSameOwner(t *testing.T) {
	srv := dpftest.New(t, applyZone())
	c := newClient(t, srv)
	zone, _ := target()
	names := []string{"_acme-challenge.a.example.jp.", "_acme-challenge.b.example.jp."}
	var wg sync.WaitGroup
	errs := make([]error, len(names))
	for i, n := range names {
		wg.Add(1)
		go func(i int, fqdn dnsname.Name) {
			defer wg.Done()
			_, errs[i] = c.Apply(context.Background(), zone, fqdn, opts(), noRecheck, presentPlan("KEY"))
		}(i, dnsname.MustParse(n))
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Apply %s: %v", names[i], err)
		}
	}
	srv.Lock()
	defer srv.Unlock()
	for _, n := range names {
		if srv.Zone("zone0000000001").Find(n, "TXT") == nil {
			t.Errorf("%s の TXT が残っていない (並行する反映に上書きされた)", n)
		}
	}
}

// FR-048: 23 文字を超えるロックオーナーは書き込みを試みずに失敗する。
func TestApplyOwnerTooLong(t *testing.T) {
	srv := dpftest.New(t, applyZone())
	c := newClient(t, srv)
	zone, fqdn := target()
	o := opts()
	o.Owner = strings.Repeat("a", 24)
	_, err := c.Apply(context.Background(), zone, fqdn, o, noRecheck, presentPlan("KEY"))
	if !errors.Is(err, dpf.ErrOwnerTooLong) || !dpf.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
}

// FR-064 / SC-014: ロックオーナーが 23 文字のとき Description は 40 文字で、切り詰めず、
// 保持者の接尾辞を含めない。
func TestDescription(t *testing.T) {
	owner := strings.Repeat("o", 23)
	d := dpf.Description(owner)
	if d != "by cert-manager("+owner+")" || len(d) != 40 {
		t.Fatalf("Description = %q (%d)", d, len(d))
	}
}

func TestApplyDefaults(t *testing.T) {
	if dpf.DefaultLockTTL != 2*time.Minute || dpf.DefaultLockWait != 5*time.Second || dpf.ChallengeTTL != 60 {
		t.Fatalf("defaults = %v %v %v", dpf.DefaultLockTTL, dpf.DefaultLockWait, dpf.ChallengeTTL)
	}
}

// parseLock は dpf-go のゾーンのラベルの値 (<保持者>-<10 桁>) を読む。
func parseLock(v string) (string, int64, bool) {
	if len(v) < 12 || v[len(v)-11] != '-' {
		return "", 0, false
	}
	n, err := strconv.ParseInt(v[len(v)-10:], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return v[:len(v)-11], n, true
}
