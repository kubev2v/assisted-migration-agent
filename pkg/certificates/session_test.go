package certificates_test

import (
	"context"
	"net"
	"os"
	"path/filepath"

	"github.com/kubev2v/forklift/pkg/nbd/announce"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/kubev2v/assisted-migration-agent/pkg/certificates"
)

// serveHelper starts forklift's announce server, the one the helper runs,
// on the server half of s.
func serveHelper(s *certificates.SessionTLS) string {
	dir := GinkgoT().TempDir()
	for name, data := range map[string][]byte{announce.CACert: s.CA, announce.ServerCert: s.ServerCert, announce.ServerKey: s.ServerKey} {
		Expect(os.WriteFile(filepath.Join(dir, name), data, 0o600)).To(Succeed())
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	addr := l.Addr().String()
	Expect(l.Close()).To(Succeed())

	srv, err := announce.New(addr, dir)
	Expect(err).NotTo(HaveOccurred())
	srv.SetReady(announce.Export{WWID: "wwid", Port: 10809, Device: "/dev/sdb"}, true)
	go func() { _ = srv.ListenAndServe() }()
	DeferCleanup(func() { _ = srv.Shutdown(context.Background()) })
	return addr
}

var _ = Describe("SessionTLS", func() {
	var s *certificates.SessionTLS

	BeforeEach(func() {
		var err error
		s, err = certificates.NewSessionTLS()
		Expect(err).NotTo(HaveOccurred())
	})

	It("lets the agent and a helper authenticate each other", func() {
		addr := serveHelper(s)
		dir := filepath.Join(GinkgoT().TempDir(), "client")
		Expect(s.WriteClientDir(dir)).To(Succeed())

		read := func(name string) []byte {
			data, err := os.ReadFile(filepath.Join(dir, name))
			Expect(err).NotTo(HaveOccurred())
			return data
		}
		client, err := announce.NewClient(read(announce.CACert), read(announce.ClientCert), read(announce.ClientKey))
		Expect(err).NotTo(HaveOccurred())

		Eventually(func() ([]announce.Export, error) {
			return client.Disks(context.Background(), addr)
		}).Should(HaveLen(1))
		info, err := os.Stat(filepath.Join(dir, announce.ClientKey))
		Expect(err).NotTo(HaveOccurred())
		Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
	})

	It("rejects an agent holding another session's certificate", func() {
		addr := serveHelper(s)
		own, err := announce.NewClient(s.CA, s.ClientCert, s.ClientKey)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error {
			_, err := own.Disks(context.Background(), addr)
			return err
		}).Should(Succeed())

		other, err := certificates.NewSessionTLS()
		Expect(err).NotTo(HaveOccurred())
		stranger, err := announce.NewClient(s.CA, other.ClientCert, other.ClientKey)
		Expect(err).NotTo(HaveOccurred())
		_, err = stranger.Disks(context.Background(), addr)
		Expect(err).To(HaveOccurred())
	})
})
