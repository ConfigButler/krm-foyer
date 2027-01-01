//go:build e2e

package e2e

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// servedCertificate opens a new connection to the krm-foyer at addr and returns the
// certificate it is given, verified against the fixture's CAs under krm-foyer's name.
func (f *fixture) servedCertificate(ctx context.Context, addr string) (*x509.Certificate, error) {
	config := f.client.Transport.(*http.Transport).TLSClientConfig.Clone()
	config.ServerName = "foyer.localhost"
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := (&tls.Dialer{Config: config}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return conn.(*tls.Conn).ConnectionState().PeerCertificates[0], nil
}

// renewedCertificate issues a certificate from the fixture's CA for the names old has, with a
// key and an end of its own: what a certificate manager puts in the Secret.
func (f *fixture) renewedCertificate(old *x509.Certificate, notAfter time.Time) (certPEM, keyPEM []byte) {
	GinkgoHelper()
	ca, err := tls.LoadX509KeyPair(filepath.Join(f.dir, "ca.crt"), filepath.Join(f.dir, "ca.key"))
	Expect(err).NotTo(HaveOccurred())
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	Expect(err).NotTo(HaveOccurred())
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: serial, Subject: old.Subject, DNSNames: old.DNSNames,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter,
	}, ca.Leaf, key.Public(), ca.PrivateKey)
	Expect(err).NotTo(HaveOccurred())
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
}

var _ = Describe("krm-foyer's certificate", Label("foyer"), func() {
	const secret = "krm-foyer-tls"
	// put replaces the Secret's pair, and waits until every pod gives it to a new connection.
	put := func(ctx context.Context, doors []door, certPEM, keyPEM []byte) *x509.Certificate {
		GinkgoHelper()
		block, _ := pem.Decode(certPEM)
		Expect(block).NotTo(BeNil())
		want, err := x509.ParseCertificate(block.Bytes)
		Expect(err).NotTo(HaveOccurred())
		patch, err := json.Marshal(map[string]any{"data": map[string]string{
			"tls.crt": base64.StdEncoding.EncodeToString(certPEM), "tls.key": base64.StdEncoding.EncodeToString(keyPEM),
		}})
		Expect(err).NotTo(HaveOccurred())
		fx.kubectl("-n", fx.foyerNamespace, "patch", "secret", secret, "--type=merge", "-p", string(patch))
		// The kubelet looks at a pod's volumes about once a minute, and whenever the pod changes.
		fx.kubectl("-n", fx.foyerNamespace, "annotate", "pods", "-l", "app.kubernetes.io/instance=krm-foyer",
			"--overwrite", "krm-foyer.test/look-at-volumes="+randomID())
		eventually(ctx, func() error {
			for _, d := range doors {
				got, err := fx.servedCertificate(ctx, d.addr)
				if err != nil {
					return fmt.Errorf("%s: %w", d.pod, err)
				}
				if !got.Equal(want) {
					return fmt.Errorf("%s gives a new connection the certificate that ends %s, want %s", d.pod, got.NotAfter, want.NotAfter)
				}
			}
			return nil
		}).WithTimeout(3 * time.Minute).Should(Succeed())
		return want
	}

	It("is renewed for new connections by the same pods, while a stream and a watch opened before it go on", func(ctx SpecContext) {
		ns := fx.namespace()
		fx.grant(ns, aliceK8sName, "configmaps", "get", "list", "watch")
		alice := signInWith(ctx, fx.browser(), alice)
		stream, watch := alice.open(ctx, configMapStream(ns)), alice.watch(ctx, "/api/v1/namespaces/"+ns+"/configmaps?watch=1")
		stream.until("synced")
		// The namespace's own, which a watch starts with.
		Expect(watch.event()).To(ContainSubstring("kube-root-ca.crt"))
		// Made before the cleanup below, and so gone after it.
		doors := fx.doorsTo(ctx, "krm-foyer")
		_, before := fx.podsOf("krm-foyer")

		By("replacing the Secret, and putting the fixture's own back afterwards")
		old, err := fx.servedCertificate(ctx, fx.foyerAddr)
		Expect(err).NotTo(HaveOccurred())
		originalCert, err := os.ReadFile(filepath.Join(fx.dir, "foyer", "tls.crt"))
		Expect(err).NotTo(HaveOccurred())
		originalKey, err := os.ReadFile(filepath.Join(fx.dir, "foyer", "tls.key"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { put(ctx, doors, originalCert, originalKey) }, NodeTimeout(4*time.Minute))
		certPEM, keyPEM := fx.renewedCertificate(old, time.Now().Add(47*time.Hour))
		renewed := put(ctx, doors, certPEM, keyPEM)

		By("being the same processes, which say when the new certificate ends")
		_, now := fx.podsOf("krm-foyer")
		Expect(now).To(Equal(before))
		Expect(fx.metricAlike("krm-foyer", "krm_foyer_tls_certificate_expiry_timestamp_seconds")).To(BeEquivalentTo(renewed.NotAfter.Unix()))

		By("delivering a change on what was opened before")
		createConfigMaps(ns, "after-the-renewal")
		added := stream.until("added")
		Expect(added[len(added)-1].Object.Metadata.Name).To(Equal("after-the-renewal"))
		Expect(watch.event()).To(ContainSubstring("after-the-renewal"))
	}, SpecTimeout(5*time.Minute))
})
