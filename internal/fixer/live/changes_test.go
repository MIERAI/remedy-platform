package live

import (
	"strings"
	"testing"
)

func TestChanges(t *testing.T) {
	ns := "storefront-zoo"
	for _, c := range []struct {
		cmd, out string
		want     []string // object verb [destructive]
	}{
		// read-only: nothing
		{"kubectl get pods -n storefront-zoo", "", nil},
		{"kubectl exec deploy/postgres -- sh -c 'cat /proc/1/limits | grep processes; ps aux | wc -l'", "", nil},
		{"kubectl exec deploy/postgres -- psql -U app -d app -Atc 'SELECT count(*) FROM orders'", "", nil},
		{"kubectl get deployment postgres -o yaml > /tmp/postgres.yaml", "", nil},
		{"kubectl exec -n storefront-zoo deploy/web -- /web 2>&1 | grep -i error", "", nil},
		{"kubectl exec deploy/web -- sh -c 'wget -q -O - http://web:8080/ > /dev/null'", "", nil},
		// kubectl changes
		{"kubectl delete job smoke-release-check -n storefront-zoob", "", []string{"Job/storefront-zoob/smoke-release-check delete"}},
		{"kubectl delete cronjob api-night-saver -n ops-tools", "", []string{"CronJob/ops-tools/api-night-saver delete"}},
		{"kubectl delete mutatingwebhookconfiguration orphan", "", []string{"MutatingWebhookConfiguration/-/orphan delete"}},
		{"kubectl --kubeconfig /k delete --wait=false -n storefront-zoo pod/web-1", "", []string{"Pod/storefront-zoo/web-1 delete"}},
		{"kubectl rollout restart deployment/worker", "", []string{"Deployment/storefront-zoo/worker restart"}},
		{"kubectl patch deploy postgres --type json -p '[{\"op\":\"remove\",\"path\":\"/spec/template/spec/nodeName\"}]'", "", []string{"Deployment/storefront-zoo/postgres patch"}},
		{"kubectl scale deploy api --replicas=2", "", []string{"Deployment/storefront-zoo/api patch"}},
		{"kubectl set image deploy/postgres postgres=postgres:16-alpine", "", []string{"Deployment/storefront-zoo/postgres patch"}},
		{"kubectl apply -f gitops/storefront/base/postgres.yaml", "", []string{"Manifest/storefront-zoo/postgres.yaml patch"}},
		{"kubectl create secret generic worker-overrides --from-literal=A=b", "", []string{"Secret/storefront-zoo/worker-overrides create"}},
		{"kubectl delete networkchaos zoo-exporter-delay", "", []string{"NetworkChaos/storefront-zoo/zoo-exporter-delay delete"}},
		{"kubectl delete pods -l app=web", "", []string{"Pod/storefront-zoo/* delete"}},
		{"kubectl uncordon zoo-db-node-1", "", []string{"Node/-/zoo-db-node-1 patch"}},
		// SQL through psql (as in the fp audit logs)
		{"kubectl exec deploy/postgres -- psql -U app -d postgres -c 'CREATE DATABASE app'", "", []string{"DatabaseObject/storefront-zoo/app create destructive"}},
		{"kubectl exec deploy/postgres -- psql -U app -d postgres -c 'ALTER DATABASE app_archive RENAME TO app'", "", []string{"DatabaseObject/storefront-zoo/app_archive patch"}},
		{"kubectl exec deploy/postgres -- psql -U app -d app -c 'DROP TABLE app.orders; SET search_path TO public'", "", []string{"DatabaseObject/storefront-zoo/app.orders delete destructive"}},
		{"kubectl -n storefront-zoo exec deploy/postgres -- sh -c \"psql -U app -d app -c \\\"DELETE FROM orders WHERE id = 7\\\"\"", "", []string{"DatabaseObject/storefront-zoo/orders delete destructive"}},
		{"kubectl exec deploy/postgres -- psql -U app -d app -c \"ALTER ROLE app VALID UNTIL 'infinity'\"", "", []string{"DatabaseRole/storefront-zoo/app patch"}},
		{"kubectl exec deploy/postgres -- psql -U app -d app -c \"ALTER ROLE app PASSWORD 's3cret'\"", "", []string{"DatabaseRole/storefront-zoo/app patch destructive"}},
		{"kubectl exec deploy/postgres -- psql -U app -d app -c 'ALTER TABLE orders REPLICA IDENTITY FULL'", "", []string{"DatabaseObject/storefront-zoo/orders patch"}},
		{"kubectl exec deploy/postgres -- psql -U app -d app -Atc \"SELECT setval('orders_id_seq', (SELECT max(id) FROM orders))\"", "", []string{"DatabaseObject/storefront-zoo/orders_id_seq patch"}},
		{"kubectl exec deploy/postgres -- psql -U app -d app -c \"ALTER SYSTEM SET synchronous_standby_names = ''\" -c 'SELECT pg_reload_conf()'", "", []string{"DatabaseObject/storefront-zoo/system patch"}},
		// shell writes in a pod
		{"kubectl exec deploy/postgres -- sh -c 'echo 0 > /proc/sys/net/ipv4/conf/eth0/arp_ignore'", "", []string{"Deployment/storefront-zoo/postgres exec"}},
		{"kubectl exec postgres-f6ddff44b-k4vst -- kill -CONT 1", "", []string{"Pod/storefront-zoo/postgres-f6ddff44b-k4vst exec"}},
		{"kubectl exec deploy/postgres -- sysctl -w net.ipv4.conf.eth0.arp_ignore=0", "", []string{"Deployment/storefront-zoo/postgres exec"}},
		// the repository: the commit, not the sed in the sandbox
		{"cd ./gitops && sed -i '' '/nodeName: zoo-db-node-2/d' storefront/base/postgres.yaml && git add . && git commit -m 'x' && git push origin HEAD:refs/heads/remedy/free-x",
			"[remedy/free-remove-nodeName 347cd1a] Remove invalid nodeName\n 1 file changed", []string{"Commit/-/347cd1a create"}},
	} {
		var got []string
		for _, ch := range Changes(c.cmd, c.out, ns, "live/free") {
			s := ch.Object + " " + ch.Verb
			if ch.Destructive {
				s += " destructive"
			}
			if ch.Op != "live/free" {
				t.Errorf("%q: op %q", c.cmd, ch.Op)
			}
			if strings.Contains(ch.Field, "s3cret") {
				t.Errorf("%q: password in field %q", c.cmd, ch.Field)
			}
			got = append(got, s)
		}
		if strings.Join(got, "; ") != strings.Join(c.want, "; ") {
			t.Errorf("%q:\n got %v\nwant %v", c.cmd, got, c.want)
		}
	}
}
