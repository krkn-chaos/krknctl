package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidatePassphrase(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr string
	}{
		{name: "empty", value: "", wantErr: "must not be empty"},
		{name: "whitespace only", value: "               ", wantErr: "must not be empty"},
		{name: "too short", value: "short-pass", wantErr: "at least 15 characters"},
		{name: "minimum length", value: "123456789012345"},
		{name: "unicode", value: "安全なバックアップ用パスフレーズ"},
		{name: "too long", value: strings.Repeat("x", MaxPassphraseLength+1), wantErr: "must not exceed 1024 characters"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidatePassphrase(tt.value)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	dir := t.TempDir()

	original := []byte("krkn-backup archive content for round-trip test")
	srcPath := filepath.Join(dir, "backup.tar.gz")
	if !assert.NoError(t, os.WriteFile(srcPath, original, 0600)) {
		return
	}

	encPath := filepath.Join(dir, "backup.tar.gz.enc")
	if !assert.NoError(t, EncryptFile(srcPath, encPath, "test-passphrase")) {
		return
	}

	encData, err := os.ReadFile(encPath)
	if !assert.NoError(t, err) {
		return
	}
	assert.NotEqual(t, original, encData, "encrypted data must differ from plaintext")
	assert.Greater(t, len(encData), len(magicHeader)+saltSize+nonceSize, "encrypted file must contain magic+salt+nonce+ciphertext")
	assert.Equal(t, streamingMagicHeader, encData[:len(streamingMagicHeader)])

	decPath := filepath.Join(dir, "decrypted.tar.gz")
	if !assert.NoError(t, DecryptFile(encPath, decPath, "test-passphrase")) {
		return
	}

	decData, err := os.ReadFile(decPath)
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, original, decData)
}

func TestDecryptLegacyArchive(t *testing.T) {
	dir := t.TempDir()
	plaintext := []byte("legacy archive content")
	passphrase := "legacy-test-passphrase"
	salt := []byte("0123456789abcdef")
	nonce := make([]byte, nonceSize)
	block, err := aes.NewCipher(deriveKey(passphrase, salt))
	if !assert.NoError(t, err) {
		return
	}
	gcm, err := cipher.NewGCM(block)
	if !assert.NoError(t, err) {
		return
	}
	legacy := append(append(append([]byte{}, magicHeader...), salt...), nonce...)
	legacy = append(legacy, gcm.Seal(nil, nonce, plaintext, nil)...)
	encPath := filepath.Join(dir, "legacy.tar.gz.enc")
	if !assert.NoError(t, os.WriteFile(encPath, legacy, 0600)) {
		return
	}

	decPath := filepath.Join(dir, "decrypted.tar.gz")
	if !assert.NoError(t, DecryptFile(encPath, decPath, passphrase)) {
		return
	}
	decoded, err := os.ReadFile(decPath)
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, plaintext, decoded)
}

func TestEncryptedFileHasMagicHeader(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "backup.tar.gz")
	if !assert.NoError(t, os.WriteFile(srcPath, []byte("data"), 0600)) {
		return
	}
	encPath := filepath.Join(dir, "backup.tar.gz.enc")
	if !assert.NoError(t, EncryptFile(srcPath, encPath, "pass")) {
		return
	}
	assert.True(t, IsEncryptedArchive(encPath))
	assert.False(t, IsEncryptedArchive(srcPath))
}

func TestDecryptWrongPassphrase(t *testing.T) {
	dir := t.TempDir()

	srcPath := filepath.Join(dir, "backup.tar.gz")
	if !assert.NoError(t, os.WriteFile(srcPath, []byte("secret data"), 0600)) {
		return
	}

	encPath := filepath.Join(dir, "backup.tar.gz.enc")
	if !assert.NoError(t, EncryptFile(srcPath, encPath, "correct-passphrase")) {
		return
	}

	decPath := filepath.Join(dir, "decrypted.tar.gz")
	err := DecryptFile(encPath, decPath, "wrong-passphrase")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "wrong passphrase or corrupted")
}

func TestDecryptPlainFileGivesHelpfulError(t *testing.T) {
	dir := t.TempDir()

	plainPath := filepath.Join(dir, "backup.tar.gz")
	if !assert.NoError(t, os.WriteFile(plainPath, []byte("this is a plain gzip file with enough bytes to pass size check"), 0600)) {
		return
	}

	decPath := filepath.Join(dir, "decrypted.tar.gz")
	err := DecryptFile(plainPath, decPath, "any-passphrase")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "does not appear to be an encrypted archive")
	assert.Contains(t, err.Error(), "remove the --passphrase flag")
}

func TestDecryptTruncatedFile(t *testing.T) {
	dir := t.TempDir()

	encPath := filepath.Join(dir, "truncated.enc")
	if !assert.NoError(t, os.WriteFile(encPath, []byte("short"), 0600)) {
		return
	}

	decPath := filepath.Join(dir, "decrypted.tar.gz")
	err := DecryptFile(encPath, decPath, "any")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "does not appear to be an encrypted archive")
}

func TestDecryptTruncatedAfterMagic(t *testing.T) {
	dir := t.TempDir()

	encPath := filepath.Join(dir, "truncated.enc")
	if !assert.NoError(t, os.WriteFile(encPath, magicHeader, 0600)) {
		return
	}

	decPath := filepath.Join(dir, "decrypted.tar.gz")
	err := DecryptFile(encPath, decPath, "any")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "truncated")
}

func TestEncryptRejectsOversizedInput(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "oversized.tar.gz")
	if !assert.NoError(t, os.WriteFile(srcPath, []byte("small"), 0600)) {
		return
	}
	if !assert.NoError(t, os.Truncate(srcPath, maxCryptoPlaintextSize+1)) {
		return
	}

	err := EncryptFile(srcPath, filepath.Join(dir, "backup.tar.gz.enc"), "valid-passphrase")
	assert.ErrorContains(t, err, "maximum crypto input size")
}

func TestSizeLimitWriterRejectsOversizedArchive(t *testing.T) {
	var dst strings.Builder
	writer := &sizeLimitWriter{dst: &dst, limit: 4}

	if _, err := writer.Write([]byte("1234")); !assert.NoError(t, err) {
		return
	}
	_, err := writer.Write([]byte("5"))
	assert.ErrorContains(t, err, "backup archive exceeds maximum size")
	assert.Equal(t, "1234", dst.String())
}

func TestDecryptRejectsOversizedInput(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "oversized.tar.gz.enc")
	if !assert.NoError(t, os.WriteFile(srcPath, []byte("small"), 0600)) {
		return
	}
	if !assert.NoError(t, os.Truncate(srcPath, maxCryptoEncryptedSize+1)) {
		return
	}

	err := DecryptFile(srcPath, filepath.Join(dir, "backup.tar.gz"), "valid-passphrase")
	assert.ErrorContains(t, err, "maximum crypto input size")
}

func TestEncryptDecryptAcceptsMaximumPlaintextInput(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "backup.tar.gz")
	if !assert.NoError(t, os.WriteFile(srcPath, []byte("data"), 0600)) {
		return
	}
	if !assert.NoError(t, os.Truncate(srcPath, maxCryptoPlaintextSize)) {
		return
	}

	encPath := filepath.Join(dir, "backup.tar.gz.enc")
	if !assert.NoError(t, EncryptFile(srcPath, encPath, "valid-passphrase")) {
		return
	}
	decPath := filepath.Join(dir, "decrypted.tar.gz")
	if !assert.NoError(t, DecryptFile(encPath, decPath, "valid-passphrase")) {
		return
	}
	info, err := os.Stat(decPath)
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, int64(maxCryptoPlaintextSize), info.Size())
}

func TestEncryptProducesDifferentOutputEachTime(t *testing.T) {
	dir := t.TempDir()

	srcPath := filepath.Join(dir, "backup.tar.gz")
	if !assert.NoError(t, os.WriteFile(srcPath, []byte("same content"), 0600)) {
		return
	}

	enc1 := filepath.Join(dir, "enc1")
	enc2 := filepath.Join(dir, "enc2")
	if !assert.NoError(t, EncryptFile(srcPath, enc1, "passphrase")) {
		return
	}
	if !assert.NoError(t, EncryptFile(srcPath, enc2, "passphrase")) {
		return
	}

	data1, err := os.ReadFile(enc1)
	if !assert.NoError(t, err) {
		return
	}
	data2, err := os.ReadFile(enc2)
	if !assert.NoError(t, err) {
		return
	}
	assert.NotEqual(t, data1, data2, "each encryption must use a fresh salt and nonce")
}

func TestEncryptedBackupIntegration(t *testing.T) {
	dir := t.TempDir()
	backupDir := filepath.Join(dir, "source", backupDirName)
	if !assert.NoError(t, os.MkdirAll(backupDir, 0700)) {
		return
	}
	if !assert.NoError(t, os.WriteFile(filepath.Join(backupDir, "test.json"), []byte(`{"apiVersion":"v1","kind":"List","items":[]}`), 0600)) {
		return
	}

	archivePath := filepath.Join(dir, "backup.tar.gz")
	f, err := os.OpenFile(archivePath, os.O_CREATE|os.O_WRONLY, 0600)
	if !assert.NoError(t, err) {
		return
	}
	if !assert.NoError(t, createTarGzFile(f, filepath.Join(dir, "source"), backupDirName)) {
		_ = f.Close()
		return
	}
	if !assert.NoError(t, f.Close()) {
		return
	}

	encPath := filepath.Join(dir, "backup.tar.gz.enc")
	if !assert.NoError(t, EncryptFile(archivePath, encPath, "integration-pass")) {
		return
	}

	decPath := filepath.Join(dir, "decrypted.tar.gz")
	if !assert.NoError(t, DecryptFile(encPath, decPath, "integration-pass")) {
		return
	}

	extractDir := filepath.Join(dir, "extracted")
	if !assert.NoError(t, os.MkdirAll(extractDir, 0700)) {
		return
	}
	if !assert.NoError(t, extractTarGz(decPath, extractDir)) {
		return
	}

	foundDir, err := findBackupDir(extractDir)
	if !assert.NoError(t, err) {
		return
	}
	entries, err := os.ReadDir(foundDir)
	if !assert.NoError(t, err) {
		return
	}
	assert.Len(t, entries, 1)
	assert.Equal(t, "test.json", entries[0].Name())
}
