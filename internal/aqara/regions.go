package aqara

import (
	"encoding/base64"
	"fmt"
	"strings"
)

// RegionInfo holds the Aqara cloud routing for a country ISO code.
type RegionInfo struct {
	Country string
	Area    string
	Host    string
}

// AppIdentity holds an Aqara AppID/AppKey signing pair.
type AppIdentity struct {
	AppID  string `json:"appid"`
	AppKey string `json:"appkey"`
}

// AreaHosts maps Aqara regional area codes to their HTTPS RPC hosts.
// Adapted from sfortis/fp2-companion (MIT).
var AreaHosts = map[string]string{
	"EU":    "https://rpc-ger.aqara.com",
	"AF":    "https://rpc-ger.aqara.com",
	"US":    "https://aiot-rpc-usa.aqara.com",
	"HMT":   "https://aiot-rpc-usa.aqara.com",
	"OTHER": "https://aiot-rpc-usa.aqara.com",
	"CN":    "https://aiot-rpc.aqara.cn",
	"RU":    "https://rpc-ru.aqara.com",
	"KR":    "https://rpc-kr.aqara.com",
	"JP":    "https://rpc-au.aqara.com",
	"AU":    "https://rpc-au.aqara.com",
	"ME":    "https://rpc-au.aqara.com",
	"SEA":   "https://rpc-au.aqara.com",
}

var regionIdentityBlobs = map[string]string{
	"EU":    "M0U4V2ZISW5CS1hVcGdZR3F6QnJZRFJPSWsxMHpkZEo6OTM4NjMzMzMxNjcyNjU1MGY0ODkxZWI3",
	"AF":    "M0U4V2ZISW5CS1hVcGdZR3F6QnJZRFJPSWsxMHpkZEo6OTM4NjMzMzMxNjcyNjU1MGY0ODkxZWI3",
	"US":    "M0U4V2ZISW5CS1hVcGdZR3F6QnJZRFJPSWsxMHpkZEo6OTM4NjMzMzMxNjcyNjU1MGY0ODkxZWI3",
	"HMT":   "M0U4V2ZISW5CS1hVcGdZR3F6QnJZRFJPSWsxMHpkZEo6OTM4NjMzMzMxNjcyNjU1MGY0ODkxZWI3",
	"OTHER": "M0U4V2ZISW5CS1hVcGdZR3F6QnJZRFJPSWsxMHpkZEo6OTM4NjMzMzMxNjcyNjU1MGY0ODkxZWI3",
	"SEA":   "M0U4V2ZISW5CS1hVcGdZR3F6QnJZRFJPSWsxMHpkZEo6OTM4NjMzMzMxNjcyNjU1MGY0ODkxZWI3",
	"AU":    "M0U4V2ZISW5CS1hVcGdZR3F6QnJZRFJPSWsxMHpkZEo6OTM4NjMzMzMxNjcyNjU1MGY0ODkxZWI3",
	"ME":    "M0U4V2ZISW5CS1hVcGdZR3F6QnJZRFJPSWsxMHpkZEo6OTM4NjMzMzMxNjcyNjU1MGY0ODkxZWI3",
	"CN":    "STBwejA1ZG50RWU1NGpOVEFsdWN3eG1jcjJlUGhHdWU6MDdhMjk5MDIyYjg3NDc4NDgwOTk0NTQ5",
	"RU":    "STBwejA1ZG50RWU1NGpOVEFsdWN3eG1jcjJlUGhHdWU6MDdhMjk5MDIyYjg3NDc4NDgwOTk0NTQ5",
	"KR":    "STBwejA1ZG50RWU1NGpOVEFsdWN3eG1jcjJlUGhHdWU6MDdhMjk5MDIyYjg3NDc4NDgwOTk0NTQ5",
	"JP":    "STBwejA1ZG50RWU1NGpOVEFsdWN3eG1jcjJlUGhHdWU6MDdhMjk5MDIyYjg3NDc4NDgwOTk0NTQ5",
}

// CountryToArea maps ISO 3166 country codes to Aqara regional area codes.
var CountryToArea = map[string]string{
	"US": "US", "UM": "US",
	"AX": "EU", "AL": "EU", "AD": "EU", "AM": "EU", "AT": "EU", "AZ": "EU",
	"BE": "EU", "BA": "EU", "BG": "EU", "HR": "EU", "CY": "EU", "CZ": "EU",
	"DK": "EU", "EE": "EU", "FO": "EU", "FI": "EU", "FR": "EU", "GE": "EU",
	"DE": "EU", "GI": "EU", "GR": "EU", "GG": "EU", "HU": "EU", "IS": "EU",
	"IE": "EU", "IM": "EU", "IT": "EU", "JE": "EU", "LV": "EU", "LI": "EU",
	"LT": "EU", "LU": "EU", "MT": "EU", "MD": "EU", "MC": "EU", "ME": "EU",
	"NL": "EU", "MK": "EU", "NO": "EU", "PL": "EU", "PT": "EU", "RO": "EU",
	"SM": "EU", "RS": "EU", "SK": "EU", "SI": "EU", "ES": "EU", "SJ": "EU",
	"SE": "EU", "CH": "EU", "TR": "EU", "UA": "EU", "GB": "EU", "VA": "EU",
	"DZ": "AF", "AO": "AF", "BJ": "AF", "BW": "AF", "IO": "AF", "BF": "AF",
	"BI": "AF", "CM": "AF", "CV": "AF", "CF": "AF", "TD": "AF", "KM": "AF",
	"CG": "AF", "CD": "AF", "CI": "AF", "DJ": "AF", "EG": "AF", "GQ": "AF",
	"ER": "AF", "SZ": "AF", "ET": "AF", "TF": "AF", "GA": "AF", "GM": "AF",
	"GH": "AF", "GN": "AF", "GW": "AF", "KE": "AF", "LS": "AF", "LR": "AF",
	"LY": "AF", "MG": "AF", "MW": "AF", "ML": "AF", "MR": "AF", "MU": "AF",
	"YT": "AF", "MA": "AF", "MZ": "AF", "NA": "AF", "NE": "AF", "NG": "AF",
	"RW": "AF", "RE": "AF", "SH": "AF", "ST": "AF", "SN": "AF", "SC": "AF",
	"SL": "AF", "SO": "AF", "ZA": "AF", "SS": "AF", "SD": "AF", "TZ": "AF",
	"TG": "AF", "TN": "AF", "UG": "AF", "EH": "AF", "ZM": "AF", "ZW": "AF",
	"HK": "HMT", "MO": "HMT", "TW": "HMT",
	"AI": "OTHER", "AQ": "OTHER", "AG": "OTHER", "AR": "OTHER", "AW": "OTHER",
	"BS": "OTHER", "BB": "OTHER", "BZ": "OTHER", "BM": "OTHER", "BO": "OTHER",
	"BV": "OTHER", "BR": "OTHER", "VG": "OTHER", "CA": "OTHER", "BQ": "OTHER",
	"KY": "OTHER", "CL": "OTHER", "CO": "OTHER", "CR": "OTHER", "CW": "OTHER",
	"DM": "OTHER", "DO": "OTHER", "EC": "OTHER", "SV": "OTHER", "FK": "OTHER",
	"GF": "OTHER", "GL": "OTHER", "GD": "OTHER", "GP": "OTHER", "GU": "OTHER",
	"GT": "OTHER", "GY": "OTHER", "HT": "OTHER", "HM": "OTHER", "HN": "OTHER",
	"JM": "OTHER", "MQ": "OTHER", "MX": "OTHER", "MS": "OTHER", "NR": "OTHER",
	"NI": "OTHER", "NU": "OTHER", "MP": "OTHER", "OTHER": "OTHER", "PA": "OTHER",
	"PY": "OTHER", "PE": "OTHER", "PR": "OTHER", "BL": "OTHER", "KN": "OTHER",
	"LC": "OTHER", "MF": "OTHER", "PM": "OTHER", "VC": "OTHER", "SX": "OTHER",
	"GS": "OTHER", "SR": "OTHER", "TK": "OTHER", "TT": "OTHER", "TC": "OTHER",
	"VI": "OTHER", "UY": "OTHER",
	"CN": "CN",
	"BY": "RU", "KZ": "RU", "KG": "RU", "RU": "RU", "TJ": "RU", "TM": "RU", "UZ": "RU",
	"KR": "KR",
	"JP": "JP",
	"AS": "AU", "AU": "AU", "CX": "AU", "CC": "AU", "CK": "AU", "FJ": "AU",
	"PF": "AU", "KI": "AU", "MH": "AU", "FM": "AU", "NC": "AU", "NZ": "AU",
	"NF": "AU", "PW": "AU", "PG": "AU", "PN": "AU", "WS": "AU", "SB": "AU",
	"TO": "AU", "TV": "AU", "VU": "AU", "WF": "AU",
	"BH": "ME", "IQ": "ME", "IL": "ME", "JO": "ME", "KW": "ME", "LB": "ME",
	"OM": "ME", "PS": "ME", "QA": "ME", "SA": "ME", "AE": "ME", "YE": "ME",
	"AF": "SEA", "BD": "SEA", "BT": "SEA", "BN": "SEA", "KH": "SEA", "IN": "SEA",
	"ID": "SEA", "LA": "SEA", "MY": "SEA", "MV": "SEA", "MN": "SEA", "MM": "SEA",
	"NP": "SEA", "PK": "SEA", "PH": "SEA", "SG": "SEA", "LK": "SEA", "TH": "SEA",
	"TL": "SEA", "VN": "SEA",
}

func RegionFor(country string) (RegionInfo, error) {
	code := strings.ToUpper(strings.TrimSpace(country))
	area, ok := CountryToArea[code]
	if !ok {
		return RegionInfo{}, fmt.Errorf("unknown country code %q", country)
	}
	return RegionInfo{Country: code, Area: area, Host: AreaHosts[area]}, nil
}

func IdentityFor(area string) (AppIdentity, bool) {
	blob, ok := regionIdentityBlobs[strings.ToUpper(strings.TrimSpace(area))]
	if !ok {
		return AppIdentity{}, false
	}
	raw, err := base64.StdEncoding.DecodeString(blob)
	if err != nil {
		return AppIdentity{}, false
	}
	b := []byte(raw)
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	appid, appkey, found := strings.Cut(string(b), ":")
	if !found || appid == "" || appkey == "" {
		return AppIdentity{}, false
	}
	return AppIdentity{AppID: appid, AppKey: appkey}, true
}
