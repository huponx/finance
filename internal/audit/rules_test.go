package audit

import (
	"testing"

	"github.com/huponx/gocommon/auditclient"
	financev1 "github.com/huponx/protogen/go/finance/v1"
)

func TestRulesAreValid(t *testing.T) {
	if err := auditclient.Validate(Rules, financev1.File_finance_v1_finance_proto); err != nil {
		t.Fatal(err)
	}
}
