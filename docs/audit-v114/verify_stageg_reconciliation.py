#!/usr/bin/env python3
"""Independent read-only verifier for C12-C15 Stage G sanitized logs.

Zero external dependencies. Reads only sanitized log files and never touches
any database, certificate, or production resource.
"""
import hashlib
import json
import sys
from pathlib import Path


def parse_kv(lines):
    data = {}
    for line in lines:
        if "=" in line:
            k, v = line.split("=", 1)
            data[k.strip()] = v.strip()
    return data


def main():
    base = Path(sys.argv[1]) if len(sys.argv) > 1 else Path(__file__).parent
    rec_path = base / "stageg_real_backup_reconciliation.log"
    c15_path = base / "stageg_c15_new_client_test.log"

    rec_lines = rec_path.read_text(encoding="utf-8").splitlines()
    c15_lines = c15_path.read_text(encoding="utf-8").splitlines()
    kv = parse_kv(rec_lines)

    checks = []

    def check(name, cond, detail=""):
        checks.append((name, bool(cond), detail))
        status = "PASS" if cond else "FAIL"
        print(f"[{status}] {name}" + (f" ({detail})" if detail else ""))

    # SHA-256 of inputs
    rec_sha = hashlib.sha256(rec_path.read_bytes()).hexdigest()
    c15_sha = hashlib.sha256(c15_path.read_bytes()).hexdigest()
    print(f"INPUT rec={rec_path.name} sha256={rec_sha}")
    print(f"INPUT c15={c15_path.name} sha256={c15_sha}")

    # C12: Deterministic DryRun hashes
    h1 = kv["DRY_RUN_1_PLAN_SHA256"]
    h2 = kv["DRY_RUN_2_PLAN_SHA256"]
    h3 = kv["DRY_RUN_3_PLAN_SHA256"]
    check("C12_dryrun_3x_identical", h1 == h2 == h3 and len(h1) == 64, h1)
    check("C12_pre_backup_integrity_ok", kv["PRE_STAGEG_BACKUP_INTEGRITY"] == "[('ok',)]")

    # C13: Zero-byte reconciliation after Apply
    before = json.loads(kv["BEFORE_SNAPSHOT"])
    post_apply = json.loads(kv["POST_APPLY"])
    post_rb = json.loads(kv["POST_ROLLBACK"])

    lot_grant, lot_avail, lot_res, lot_cons = post_apply["lot_sum"][1:5]
    alloc_cnt, alloc_asg, alloc_cons = post_apply["alloc_sum"]
    src_cnt, src_asg, src_cons = post_apply["alloc_source_sum"]
    ledger_cnt, ledger_net = post_apply["ledger_net_sum"]

    check("C13_integrity_ok", post_apply["integrity_check"] == [["ok"]])
    check("C13_lot_alloc_source_granted_match", lot_grant == alloc_asg == src_asg, str(lot_grant))
    check("C13_lot_alloc_source_consumed_match", lot_cons == alloc_cons == src_cons, str(lot_cons))
    check("C13_alloc_source_count_match", alloc_cnt == src_cnt == 40, str(alloc_cnt))
    check("C13_ledger_zero_byte_diff", (lot_grant - lot_cons) == ledger_net, f"net={ledger_net}")
    check("C13_lot_available_and_reserved_zero", lot_avail == 0 and lot_res == 0)
    check("C13_traffics_unchanged_apply", before["client_traffics_total"] == post_apply["client_traffics_total"])
    check("C13_fk_rows_preserved_apply", before["fk_violations"] == post_apply["fk_violations"] and len(post_apply["fk_violations"]) == 3)

    # C14: Exact Rollback invariants
    rb_res = json.loads(kv["ROLLBACK_RESULT"])
    check("C14_rollback_reported_true", rb_res.get("rolledBack") is True)
    check("C14_integrity_ok_after_rollback", post_rb["integrity_check"] == [["ok"]])
    check("C14_quota_closed", post_rb["quota_rows"] == [[1, 6, "closed"]])
    check("C14_lot_revoked", post_rb["lot_rows"][0][1] == "revoked")
    check("C14_alloc_and_source_zero", post_rb["alloc_count"] == 0 and post_rb["alloc_source_count"] == 0)
    check("C14_ledger_net_zero", post_rb["ledger_net_sum"][1] == 0, str(post_rb["ledger_net_sum"]))
    check("C14_traffics_unchanged_rollback", before["client_traffics_total"] == post_rb["client_traffics_total"])
    check("C14_fk_rows_preserved_rollback", before["fk_violations"] == post_rb["fk_violations"])
    check("C14_reseller_profiles_unchanged", before["reseller_profiles"] == post_apply["reseller_profiles"] == post_rb["reseller_profiles"])

    # C15: MaxClients refusal, refund, new client allocation, cleanup refund
    c15_text = "\n".join(c15_lines)
    check("C15A_max_clients_refused", 'quota maxClients limit reached: allocated=40 requested=1 max=40' in c15_text)
    check("C15B_refund_bytes_exact", "C15B_REFUNDED_BYTES=5473982818" in c15_text)
    check("C15B_new_client_alloc_balance_exact", "available=4400240994" in c15_text and (5473982818 - 1073741824) == 4400240994)
    check("C15B_source_lot_link_verified", "C15B_LINK_VERIFIED: alloc_id=41 quota_id=1 group_id=2 source_lot_id=1 source_assigned=1073741824 state=active" in c15_text)
    check("C15C_cleanup_refund_restored", "C15C_CLEANUP_REFUNDED_BYTES=1073741824" in c15_text and "ledger_count=48 ledger_sum=433592441961" in c15_text)

    passed = sum(1 for _, ok, _ in checks if ok)
    total = len(checks)
    print(f"SUMMARY: {passed}/{total} CHECKS PASSED")
    sys.exit(0 if passed == total else 1)


if __name__ == "__main__":
    main()
