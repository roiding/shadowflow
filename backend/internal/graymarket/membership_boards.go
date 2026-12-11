package graymarket

import (
	"regexp"
	"strings"
)

var excludedMembershipConcepts = map[string]string{
	"BK0498": "AB股",
	"BK0499": "AH股",
	"BK0500": "HS300_",
	"BK0501": "次新股",
	"BK0511": "ST股",
	"BK0520": "社保重仓",
	"BK0528": "转债标的",
	"BK0535": "QFII重仓",
	"BK0536": "基金重仓",
	"BK0552": "机构重仓",
	"BK0567": "股权激励",
	"BK0568": "深成500",
	"BK0596": "融资融券",
	"BK0610": "央视50_",
	"BK0611": "上证50_",
	"BK0612": "上证180_",
	"BK0636": "B股",
	"BK0638": "创业成份",
	"BK0685": "举牌",
	"BK0697": "IPO受益",
	"BK0701": "中证500",
	"BK0705": "上证380",
	"BK0707": "沪股通",
	"BK0718": "证金持股",
	"BK0742": "创业板综",
	"BK0743": "深证100R",
	"BK0803": "股权转让",
	"BK0804": "深股通",
	"BK0815": "昨日涨停",
	"BK0816": "昨日连板",
	"BK0817": "昨日触板",
	"BK0821": "MSCI中国",
	"BK0823": "养老金",
	"BK0867": "富时罗素",
	"BK0868": "GDR",
	"BK0879": "标准普尔",
	"BK0999": "茅指数",
	"BK1000": "宁组合",
	"BK1050": "昨日涨停_含一字",
	"BK1051": "昨日连板_含一字",
	"BK1053": "低价股",
	"BK1059": "百元股",
	"BK1108": "科创板做市股",
	"BK1112": "破净股",
	"BK1158": "微盘股",
	"BK1181": "并购重组概念",
	"BK1198": "2025三季报预增",
	"BK1199": "2025三季报预减",
	"BK1628": "2025三季报扭亏",
	"BK1630": "昨日首板",
	"BK1631": "昨日炸板",
	"BK1632": "昨日高换手",
	"BK1633": "昨日高振幅",
	"BK1635": "长期破净",
	"BK1636": "红利破净股",
	"BK1637": "东方财富热股",
	"BK1638": "最近多板",
	"BK1639": "周期股",
	"BK1640": "价值股",
	"BK1641": "红利股",
	"BK1642": "微利股",
	"BK1643": "小盘股",
	"BK1644": "微盘精选",
	"BK1645": "昨日打二板以上表现",
	"BK1661": "行业龙头",
	"BK1662": "权重股",
	"BK1663": "大盘股",
	"BK1664": "中盘股",
	"BK1665": "大盘成长",
	"BK1666": "大盘价值",
	"BK1667": "小盘成长",
	"BK1668": "小盘价值",
	"BK1669": "中盘成长",
	"BK1670": "中盘价值",
	"BK1671": "超跌股",
	"BK1672": "破发股",
	"BK1673": "破增发价股",
	"BK1674": "近期新高",
	"BK1675": "历史新高",
	"BK1676": "百日新高",
	"BK1680": "2026一季报预增",
	"BK1681": "2026一季报预减",
	"BK1682": "2026一季报扭亏",
	"BK1684": "QFII新进",
	"BK1685": "保险重仓",
	"BK1686": "保险新进",
	"BK1687": "北上重仓",
	"BK1688": "大基金持股",
	"BK1689": "基金减仓",
	"BK1690": "基金增仓",
	"BK1692": "券商重仓",
	"BK1693": "近期摘帽",
	"BK1694": "社保新进",
	"BK1695": "私募重仓",
	"BK1696": "私募新进",
	"BK1697": "信托重仓",
	"BK1698": "股权集中",
	"BK1699": "股权分散",
	"BK1700": "密集调研",
	"BK1705": "风险提示",
	"BK1710": "先进制造风格",
	"BK1711": "消费风格",
	"BK1712": "医药医疗风格",
	"BK1713": "科技风格",
	"BK1714": "金融地产风格",
	"BK1715": "趋势股",
	"BK1716": "反转股",
	"BK1717": "题材股",
	"BK1719": "连续亏损",
	"BK1721": "高成长股",
	"BK1722": "高市净率",
	"BK1723": "低市净率",
	"BK1724": "高市盈率",
	"BK1725": "低市盈率",
	"BK1726": "定增破发",
	"BK1727": "定增股",
	"BK1728": "定增预案",
	"BK1729": "增发预案指数",
	"BK1730": "增发募集指数",
	"BK1733": "增持计划",
	"BK1734": "减持计划",
	"BK1735": "股东户数减少",
	"BK1736": "股东户数增加",
	"BK1737": "回购计划",
	"BK1742": "控制权变更",
	"BK1743": "券商金股",
	"BK1749": "2026中报预增",
	"BK1750": "2026中报扭亏",
	"BK1751": "2026中报首亏",
	"BK1752": "2026中报预减",
	"BK1754": "2026三季报首亏",
	"BK1755": "2026三季报预增",
	"BK1756": "2026三季报预减",
	"BK1757": "2026三季报扭亏",
}

var excludedMembershipConceptNames = func() map[string]struct{} {
	names := make(map[string]struct{}, len(excludedMembershipConcepts))
	for _, name := range excludedMembershipConcepts {
		names[name] = struct{}{}
	}
	for _, alias := range []string{
		"沪深300", "上证50", "上证180", "央视50", "深证100", "创业板指", "科创50", "北证50", "中证1000", "中证2000", "中证A500",
		"转融券", "机构调研", "回购增持", "成长风格", "价值风格", "质量风格", "低波风格", "注册制次新股", "新股与次新股",
		"高股息", "高分红", "低估值", "高估值", "热门股", "强势股", "涨停股", "跌停股", "连板股",
	} {
		names[alias] = struct{}{}
	}
	return names
}()

var (
	rollingMembershipScreen  = regexp.MustCompile(`^(?:昨日|今日|当日|盘中|早盘|午后|最近|近期|近?[0-9一二三四五六七八九十百]+[日天周])(?:高换手|高振幅|涨停|跌停|连板|首板|触板|炸板|多板|新高|新低|大涨|大跌)(?:[_（(]?含一字(?:板)?[）)]?)?(?:表现)?$`)
	periodicMembershipScreen = regexp.MustCompile(`^(?:20[0-9]{2}年?)?(?:一季报|中报|半年报|三季报|年报)(?:业绩)?(?:预增|预减|预盈|预亏|扭亏|首亏|续亏|续盈|略增|略减)$`)
	holdingsMembershipScreen = regexp.MustCompile(`^(?:QFII|ETF|北上|陆股通|外资|基金|社保|保险|券商|私募|信托|养老金|机构)(?:重仓|持股|新进|增仓|减仓)$`)
)

func IsExcludedMembershipBoard(boardType BoardType, boardCode, boardName string) bool {
	if boardType != BoardConcept {
		return false
	}
	if _, excluded := excludedMembershipConcepts[boardCode]; excluded {
		return true
	}
	name := strings.ToUpper(strings.TrimSpace(boardName))
	if _, excluded := excludedMembershipConceptNames[name]; excluded {
		return true
	}
	return rollingMembershipScreen.MatchString(name) || periodicMembershipScreen.MatchString(name) || holdingsMembershipScreen.MatchString(name)
}
