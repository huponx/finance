package service

import (
	"testing"

	"github.com/huponx/gocommon/grpcserver"
	financev1 "github.com/huponx/protogen/go/finance/v1"
)

// Every RPC of FinanceService has exactly one rule and every name in them is declared in permissions.proto.
func TestCoverage(t *testing.T) {
	grpcserver.CheckCoverage(t, financev1.File_finance_v1_finance_proto, financev1.File_finance_v1_permissions_proto)
	for _, m := range financev1.FinanceService_ServiceDesc.Methods {
		full := "/" + financev1.FinanceService_ServiceDesc.ServiceName + "/" + m.MethodName
		if _, ok := Permissions[full]; !ok {
			t.Errorf("%s is not in Permissions", full)
		}
	}
}

func TestPermissionsOfTheMethods(t *testing.T) {
	cases := map[string]string{
		"ListAccounts": "finance:ledger:read", "GetDashboard": "finance:ledger:read", "GetReport": "finance:ledger:read",
		"CreateTransaction": "finance:ledger:write", "CreateTransfer": "finance:ledger:write", "RecordDebtPayment": "finance:ledger:write",
		"SetWorkspaceBudget": "finance:ledger:write", "UpdateSettings": "finance:settings:write", "GetSettings": "finance:ledger:read",
	}
	for m, want := range cases {
		r := Permissions["/finance.v1.FinanceService/"+m]
		if len(r.Any) != 1 || r.Any[0] != want || len(r.All) != 0 || r.Public {
			t.Errorf("%s: %+v, want %s", m, r, want)
		}
	}
}
