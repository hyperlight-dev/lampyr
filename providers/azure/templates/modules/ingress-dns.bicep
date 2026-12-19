param installationId string
param zoneName string
param recordName string

resource zone 'Microsoft.Network/dnsZones@2018-05-01' existing = {
  name: zoneName
}

var wildcardRecord = empty(recordName) ? '*' : '*.${recordName}'
var defaultWildcardRecord = empty(recordName) ? '*.default' : '*.default.${recordName}'

output zoneId string = zone.id
output recordSetIds array = [for name in [
  wildcardRecord
  defaultWildcardRecord
]: resourceId('Microsoft.Network/dnsZones/A', zoneName, name)]
