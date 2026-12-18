package consts

import (
	"time"
)

const RandomTokenPrefix = "ytct-ytop-"
const RandomTokenBytes = 30

const AdminLoginSecretKey = "login"
const AdminPasswordSecretKey = "password"
const AdminTokenSecretKey = "token"

const DefaultCABundlePath = "/etc/ssl/certs/ca-certificates.crt"

const HydraPersistenceUploaderUserName = "robot-hydra-persistence-uploader"
const TimbertruckUserName = "robot-timbertruck"

const UIUserName = "robot-ui"
const StrawberryControllerUserName = "robot-strawberry-controller"
const YtsaurusOperatorUserName = "robot-ytsaurus-k8s-operator"

const YQLAgentUserName = "yql_agent"
const YQLAgentExecUserName = "yql_agent_exec"
const YQLUDFUploaderUserName = "yql_udf_uploader"
const YQLUDFMetaUserName = "yql_udf_meta_runner"

const StartUID = 19500

const DefaultHTTPProxyRole = "default"
const DefaultName = "default"
const DefaultMedium = "default"

const MaxChunkStoreLocationReserve = 25 << 30 // 25GiB

const MaxSlotLocationReserve = 10 << 30 // 10GiB

const DefaultLogsLocationReserve = 100 << 20 // 100MiB
const MaxLogsLocationReserve = 1 << 30       // 1GiB
const DefaultLogsPath = "/var/log"

const DefaultStrawberryControllerFamily = "chyt"

func GetDefaultStrawberryControllerFamilies() []string {
	return []string{"chyt", "jupyt"}
}

const DefaultTimbertruckDirectoryPath = "//sys/admin/logs"

const DefaultImageHeaterConcurrency = 100

const DefaultClusterStatusPollPeriod = time.Minute

const DefaultMasterChangelogsCountToKeep = 10
const DefaultMasterSnapshotsCountToKeep = 10
