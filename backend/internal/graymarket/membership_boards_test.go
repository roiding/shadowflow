package graymarket

import "testing"

func TestExcludedConceptBoardIdentitiesAndNames(testingT *testing.T) {
	for code, name := range excludedMembershipConcepts {
		if !IsExcludedMembershipBoard(BoardConcept, code, "") {
			testingT.Errorf("known screening board %s (%s) was not excluded by code", code, name)
		}
		if !IsExcludedMembershipBoard(BoardConcept, "BK9999", name) {
			testingT.Errorf("known screening label %s was not excluded by name", name)
		}
		if IsExcludedMembershipBoard(BoardIndustry, code, name) {
			testingT.Errorf("concept-only rule applied to industry %s (%s)", code, name)
		}
	}
}

func TestMembershipBoardClassificationBoundaries(testingT *testing.T) {
	for _, name := range []string{
		" 昨日高振幅 ", "昨日涨停（含一字板）", "近5日高换手", "盘中新高", "2027年三季报预增",
		"半年报首亏", "qfii重仓", "沪深300", "定增预案", "风险提示", "北上重仓", "ETF重仓", "基金新进",
	} {
		if !IsExcludedMembershipBoard(BoardConcept, "BK9999", name) {
			testingT.Errorf("screening label %q was not excluded", name)
		}
	}
	for _, name := range []string{
		"CPO概念", "商业航天", "人形机器人", "高端装备", "低空经济", "海外业务", "科创板做市商",
		"参股保险", "保险科技", "期货概念", "券商概念", "养老概念", "央国企改革", "外资背景", "广东自贸区",
		"先进制造", "新能源", "时空大数据", "气象预警", "2027人工智能", "高带宽内存",
	} {
		if IsExcludedMembershipBoard(BoardConcept, "BK9999", name) {
			testingT.Errorf("structural concept %q was incorrectly excluded", name)
		}
	}
}
