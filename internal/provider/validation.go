package provider

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/colony-2/pulse-macvz/internal/backend"
	"github.com/colony-2/pulse-macvz/internal/config"
)

// ColdValidationScript exercises the actual installed c2j as the job user. Its
// synthetic lease can only reach a loopback fixture which never grants work.
func ColdValidationScript(base config.Base, companion bool) string {
	checks := "test ! -e /var/db/pulse-macvz/intent\ntest ! -e /var/db/pulse-tart/intent\n"
	if companion {
		checks += "command -v dockerd\nsudo -n systemctl start docker\nsudo -n docker info >/dev/null\n"
	} else {
		if base.OS != "linux" {
			checks += fmt.Sprintf("test \"$(sw_vers -productVersion)\" = %s\n", shell(base.OSVersion))
		}
		checks += "/opt/pulse-tart/bin/c2j version\n/opt/pulse-tart/bin/pulse-tart-guest version\n"
		checks += coldHealthCapabilityCheck("/opt/pulse-tart/bin/c2j")
		if slices.Contains(base.Capabilities, "docker") {
			checks += "/opt/pulse-tart/bin/docker --version\n"
		}
		checks += coldNixReadiness()
		checks += "sudo -n /opt/pulse-tart/bin/python3 - <<'PULSE_HEALTH_VALIDATION'\n" + healthValidation + "\nPULSE_HEALTH_VALIDATION\n"
		if base.OS == "linux" && slices.Contains(base.Capabilities, "kvm") {
			checks += "sudo -n -u pulseworker /opt/pulse-tart/bin/python3 - <<'PULSE_KVM_VALIDATION'\nimport os,fcntl\nk=os.open('/dev/kvm',os.O_RDWR)\nassert fcntl.ioctl(k,0xAE00,0)==12\nv=fcntl.ioctl(k,0xAE01,0)\nos.close(v);os.close(k)\nPULSE_KVM_VALIDATION\n"
		}
	}
	return "exec /bin/bash <<'PULSE_VALIDATE'\nset -eu\ntrap 'code=$?; trap - EXIT; echo PULSE_VALIDATION_EXIT=$code; sleep 3; sudo -n shutdown -h now; exit $code' EXIT\n" + checks + "echo PULSE_COLD_IMAGE_VALIDATED\nsync\nPULSE_VALIDATE\n"
}

// Check the executable rather than a version label: latest releases may predate
// the health endpoint required by cold-image publication and launch monitoring.
func coldHealthCapabilityCheck(command string) string {
	return "pulse_c2j_help=$(" + shell(command) + " run with-lease --help 2>&1) || pulse_c2j_help=''\n" +
		"case \"$pulse_c2j_help\" in\n *--health-port*) ;;\n *) echo PULSE_VALIDATION_UNSUPPORTED_C2J_HEALTH; echo 'c2j lacks --health-port; rerun setup with --c2j-version main or a health-capable release'; exit 64 ;;\nesac\n"
}

func ColdValidationFailure(events []backend.Event) error {
	for _, e := range events {
		for _, line := range strings.Split(e.Payload+"\n"+e.Message, "\n") {
			switch strings.TrimSpace(line) {
			case "PULSE_VALIDATION_UNSUPPORTED_C2J_HEALTH", "Error: unknown flag: --health-port":
				return errors.New("prepared c2j lacks --health-port, required for worker health monitoring; rerun setup with --c2j-version main or a health-capable release (latest means latest release, not main)")
			}
		}
	}
	return errors.New("cold guest checks failed or did not finish successfully")
}

const healthValidation = `import http.server,json,os,pwd,signal,subprocess,threading,time,urllib.request,tempfile
stop=threading.Event()
class Handler(http.server.BaseHTTPRequestHandler):
 def do_POST(self): stop.wait(30)
 def do_GET(self): stop.wait(30)
 def log_message(self,*args): pass
server=http.server.ThreadingHTTPServer(('127.0.0.1',0),Handler)
threading.Thread(target=server.serve_forever,daemon=True).start()
user=pwd.getpwnam('pulseworker')
def account():
 os.initgroups(user.pw_name,user.pw_gid)
 os.setgid(user.pw_gid);os.setuid(user.pw_uid)
env=dict(os.environ,HOME=user.pw_dir,PULSE_TENANT_ID='image-validation')
command=['/opt/pulse-tart/bin/c2j','run','with-lease','--jobdb','http://127.0.0.1:%d/image-validation'%server.server_port,'--job-id','startup-test','--lease-file','-','--ci','--input-mode','fail','--health-port','8080']
with tempfile.TemporaryFile() as output:
 process=subprocess.Popen(command,stdin=subprocess.PIPE,stdout=output,stderr=output,env=env,cwd=user.pw_dir,preexec_fn=account,start_new_session=True)
 try:
  process.stdin.write(json.dumps(dict(version=2,tenantId='image-validation',jobId='startup-test',leaseId='fixture',leaseToken='fixture')).encode());process.stdin.close()
  deadline=time.monotonic()+15
  while True:
   try:
    with urllib.request.build_opener(urllib.request.ProxyHandler({})).open('http://127.0.0.1:8080/health',timeout=1) as response:
     health=json.load(response)
     assert health['tenant_id']=='image-validation' and health['job_id']=='startup-test'
     break
   except Exception:
    if process.poll() is not None or time.monotonic()>deadline:
     output.seek(0);print(output.read(16000).decode(errors='replace'));raise
    time.sleep(.1)
  print('PULSE_C2J_HEALTH_VALIDATED')
 finally:
  try: os.killpg(process.pid,signal.SIGTERM)
  except ProcessLookupError: pass
  try: process.wait(timeout=3)
  except subprocess.TimeoutExpired:
   os.killpg(process.pid,signal.SIGKILL);process.wait()
  stop.set();server.shutdown();server.server_close()
`

func coldNixReadiness() string {
	command := "sudo -n -H -u pulseworker env PATH=/opt/pulse-tart/bin:/nix/var/nix/profiles/default/bin:/usr/local/bin:/usr/bin:/bin nix --extra-experimental-features nix-command store ping --store daemon"
	return "echo PULSE_BOOTSTRAP_STAGE_nix_daemon\nfor ((i=0;i<60;i++)); do\n if " + command + " >/dev/null 2>&1; then break; fi\n sleep 1\ndone\n" + command + "\n"
}

// ColdValidationReceipt requires both completed checks and a successful shell
// exit. A check marker alone cannot hide a later sync/trap failure.
func ColdValidationReceipt(events []backend.Event) (passed, finished bool) {
	checked, failed, zero := false, false, false
	for _, e := range events {
		for _, line := range strings.Split(e.Payload+"\n"+e.Message, "\n") {
			line = strings.TrimSpace(line)
			if line == "PULSE_COLD_IMAGE_VALIDATED" {
				checked = true
			}
			if value, ok := strings.CutPrefix(line, "PULSE_VALIDATION_EXIT="); ok {
				code, err := strconv.Atoi(value)
				if err != nil {
					continue
				}
				finished = true
				zero = zero || code == 0
				failed = failed || code != 0
			}
		}
	}
	return checked && zero && !failed, finished
}
