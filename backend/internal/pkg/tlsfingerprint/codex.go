package tlsfingerprint

import (
	"crypto/tls"

	utls "github.com/refraction-networking/utls"
)

// Codex0177 advertises a sampled Linux Codex 0.177.4 ClientHello parameter set.
// The transport uses uTLS; this profile does not change its TLS implementation.
var Codex0177 = &Profile{
	Name: "Codex Linux 0.177.4",
	CipherSuites: []uint16{
		tls.TLS_AES_256_GCM_SHA384,
		tls.TLS_CHACHA20_POLY1305_SHA256,
		tls.TLS_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		utls.FAKE_TLS_DHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
		tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
		0xccaa, // TLS_DHE_RSA_WITH_CHACHA20_POLY1305_SHA256
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		utls.FAKE_TLS_DHE_RSA_WITH_AES_128_GCM_SHA256,
		utls.DISABLED_TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA384,
		utls.DISABLED_TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA384,
		utls.FAKE_TLS_DHE_RSA_WITH_AES_256_CBC_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256,
		tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256,
		utls.FAKE_TLS_DHE_RSA_WITH_AES_128_CBC_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
		tls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
		utls.FAKE_TLS_DHE_RSA_WITH_AES_256_CBC_SHA,
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
		tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
		utls.FAKE_TLS_DHE_RSA_WITH_AES_128_CBC_SHA,
		tls.TLS_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_RSA_WITH_AES_128_GCM_SHA256,
		utls.DISABLED_TLS_RSA_WITH_AES_256_CBC_SHA256,
		tls.TLS_RSA_WITH_AES_128_CBC_SHA256,
		tls.TLS_RSA_WITH_AES_256_CBC_SHA,
		tls.TLS_RSA_WITH_AES_128_CBC_SHA,
	},
	Extensions: []uint16{
		0xff01, // renegotiation_info
		0x0000, // server_name
		0x000b, // ec_point_formats
		0x000a, // supported_groups
		0x0023, // session_ticket
		0x0016, // encrypt_then_mac
		0x0017, // extended_master_secret
		0x000d, // signature_algorithms
		0x002b, // supported_versions
		0x002d, // psk_key_exchange_modes
		0x0033, // key_share
	},
	Curves: []uint16{
		uint16(tls.X25519MLKEM768),
		uint16(tls.X25519),
		uint16(tls.CurveP256),
		0x001e, // x448
		uint16(tls.CurveP384),
		uint16(tls.CurveP521),
		uint16(utls.FakeCurveFFDHE2048),
		uint16(utls.FakeCurveFFDHE3072),
	},
	PointFormats: []uint16{
		0, // uncompressed
	},
	SignatureAlgorithms: []uint16{
		uint16(tls.MLDSA65),
		uint16(tls.MLDSA87),
		uint16(tls.MLDSA44),
		uint16(tls.ECDSAWithP256AndSHA256),
		uint16(tls.ECDSAWithP384AndSHA384),
		uint16(tls.ECDSAWithP521AndSHA512),
		uint16(tls.Ed25519),
		0x0808, // ed448
		0x081a, // ecdsa_brainpoolP256r1tls13_sha256
		0x081b, // ecdsa_brainpoolP384r1tls13_sha384
		0x081c, // ecdsa_brainpoolP512r1tls13_sha512
		0x0809, // rsa_pss_pss_sha256
		0x080a, // rsa_pss_pss_sha384
		0x080b, // rsa_pss_pss_sha512
		uint16(tls.PSSWithSHA256),
		uint16(tls.PSSWithSHA384),
		uint16(tls.PSSWithSHA512),
		uint16(tls.PKCS1WithSHA256),
		uint16(tls.PKCS1WithSHA384),
		uint16(tls.PKCS1WithSHA512),
		uint16(utls.FakeECDSAWithSHA224),
		uint16(utls.FakePKCS1WithSHA224),
		0x0302, // dsa_sha224 (TLS 1.2)
		uint16(utls.FakeSHA256WithDSA),
		0x0502, // dsa_sha384 (TLS 1.2)
		0x0602, // dsa_sha512 (TLS 1.2)
	},
	SupportedVersions: []uint16{
		tls.VersionTLS13,
		tls.VersionTLS12,
	},
	KeyShareGroups: []uint16{
		uint16(tls.X25519MLKEM768),
		uint16(tls.X25519),
	},
	PSKModes: []uint16{
		uint16(utls.PskModeDHE),
	},
}
