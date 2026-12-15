package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/pbkdf2"
)

const (
	saltSize                     = 16
	nonceSize                    = 12 // AES-GCM standard nonce
	keySize                      = 32 // AES-256
	gcmTagSize                   = 16
	cryptoChunkSize              = 1 << 20
	cryptoChunkHeaderSize        = 4
	cryptoChunkFinalFlag         = uint32(1 << 31)
	cryptoChunkLengthMask        = ^cryptoChunkFinalFlag
	pbkdf2Iter                   = 600_000
	encryptedSuffix              = ".enc"
	maxCryptoPlaintextSize int64 = 100 << 20
	maxCryptoEncryptedSize       = maxCryptoPlaintextSize + int64(len(streamingMagicHeaderString)) + saltSize + nonceSize + int64(((maxCryptoPlaintextSize+cryptoChunkSize-1)/cryptoChunkSize)+1)*(cryptoChunkHeaderSize+gcmTagSize)
	// MinPassphraseLength is the minimum length for backup encryption keys.
	MinPassphraseLength = 15
	// MaxPassphraseLength limits input size while allowing long passphrases.
	MaxPassphraseLength = 1024
)

const magicHeaderString = "KRKN-ENC\x01"
const streamingMagicHeaderString = "KRKN-ENC\x02"

// magicHeader identifies the original single-message encrypted archive format.
var magicHeader = []byte(magicHeaderString)

// streamingMagicHeader identifies the current chunked encrypted archive
// format. New archives use this format so encryption and decryption remain
// bounded-memory operations.
var streamingMagicHeader = []byte(streamingMagicHeaderString)

// ValidatePassphrase validates a passphrase at backup/restore boundaries.
// It intentionally uses length rather than character-composition rules so
// spaces and Unicode passphrases remain usable.
func ValidatePassphrase(passphrase string) error {
	if strings.TrimSpace(passphrase) == "" {
		return fmt.Errorf("passphrase must not be empty")
	}
	length := utf8.RuneCountInString(passphrase)
	if length < MinPassphraseLength {
		return fmt.Errorf("passphrase must be at least %d characters", MinPassphraseLength)
	}
	if length > MaxPassphraseLength {
		return fmt.Errorf("passphrase must not exceed %d characters", MaxPassphraseLength)
	}
	return nil
}

// IsEncryptedArchive reports whether the file at path begins with the krkn
// encrypted-archive magic header.
func IsEncryptedArchive(path string) bool {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return false
	}
	defer root.Close()

	file, err := root.Open(filepath.Base(path))
	if err != nil {
		return false
	}
	defer file.Close()

	header := make([]byte, len(streamingMagicHeader))
	if _, err := io.ReadFull(file, header); err != nil {
		return false
	}
	return equalBytes(header, magicHeader) || equalBytes(header, streamingMagicHeader)
}

func deriveKey(passphrase string, salt []byte) []byte {
	return pbkdf2.Key([]byte(passphrase), salt, pbkdf2Iter, keySize, sha256.New)
}

// EncryptFile encrypts srcPath with AES-256-GCM using a key derived from
// passphrase via PBKDF2 and writes the result to dstPath. The current format
// encrypts independent 1 MiB chunks so memory use does not grow with archive
// size. Each chunk has its own nonce and authentication tag.
func EncryptFile(srcPath, dstPath, passphrase string) error {
	srcRoot, src, info, err := openRootedReadFile(srcPath)
	if err != nil {
		return fmt.Errorf("failed to read archive for encryption: %w", err)
	}
	defer srcRoot.Close()
	defer src.Close()
	if info.Size() > maxCryptoPlaintextSize {
		return fmt.Errorf("archive exceeds maximum crypto input size (%d MB)", maxCryptoPlaintextSize/(1<<20))
	}

	salt := make([]byte, saltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return fmt.Errorf("failed to generate salt: %w", err)
	}

	key := deriveKey(passphrase, salt)
	block, err := aes.NewCipher(key)
	if err != nil {
		return fmt.Errorf("failed to create cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("failed to create GCM: %w", err)
	}

	baseNonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, baseNonce); err != nil {
		return fmt.Errorf("failed to generate nonce: %w", err)
	}

	dstDir := filepath.Dir(dstPath)
	tmpFile, err := os.CreateTemp(dstDir, ".krkn-encrypt-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create staging file: %w", err)
	}
	tmpName := tmpFile.Name()
	removeOutput := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpName)
	}
	if err := writeAll(tmpFile, streamingMagicHeader); err != nil {
		removeOutput()
		return fmt.Errorf("failed to write encrypted file header: %w", err)
	}
	if err := writeAll(tmpFile, salt); err != nil {
		removeOutput()
		return fmt.Errorf("failed to write encrypted file salt: %w", err)
	}
	if err := writeAll(tmpFile, baseNonce); err != nil {
		removeOutput()
		return fmt.Errorf("failed to write encrypted file nonce: %w", err)
	}

	buffer := make([]byte, cryptoChunkSize)
	var total int64
	var chunkIndex uint32
	for {
		read, readErr := io.ReadFull(src, buffer)
		if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
			removeOutput()
			return fmt.Errorf("failed to read archive for encryption: %w", readErr)
		}
		if readErr == io.EOF {
			read = 0
		}
		total += int64(read)
		if total > maxCryptoPlaintextSize {
			removeOutput()
			return fmt.Errorf("archive exceeds maximum crypto input size (%d MB)", maxCryptoPlaintextSize/(1<<20))
		}
		final := readErr == io.EOF || readErr == io.ErrUnexpectedEOF
		if err := writeEncryptedChunk(tmpFile, gcm, baseNonce, chunkIndex, buffer[:read], final); err != nil {
			removeOutput()
			return fmt.Errorf("failed to write encrypted chunk: %w", err)
		}
		chunkIndex++
		if final {
			break
		}
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("failed to close encrypted file: %w", err)
	}
	if err := os.Link(tmpName, dstPath); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("failed to create encrypted file: %w", err)
	}
	_ = os.Remove(tmpName)
	return nil
}

// DecryptFile decrypts srcPath using AES-256-GCM with a key derived from
// passphrase via PBKDF2 and writes the plaintext to dstPath.
func DecryptFile(srcPath, dstPath, passphrase string) error {
	srcRoot, src, info, err := openRootedReadFile(srcPath)
	if err != nil {
		return fmt.Errorf("failed to read encrypted archive: %w", err)
	}
	defer srcRoot.Close()
	defer src.Close()
	if info.Size() > maxCryptoEncryptedSize {
		return fmt.Errorf("archive exceeds maximum crypto input size (%d MB)", maxCryptoEncryptedSize/(1<<20))
	}

	header := make([]byte, len(streamingMagicHeader))
	if _, err := io.ReadFull(src, header); err != nil {
		return fmt.Errorf("file does not appear to be an encrypted archive (too small)")
	}
	if equalBytes(header, magicHeader) {
		return decryptLegacyFile(srcPath, dstPath, passphrase)
	}
	if !equalBytes(header, streamingMagicHeader) {
		return fmt.Errorf("file does not appear to be an encrypted archive; if this is a plain .tar.gz, remove the --passphrase flag")
	}

	return decryptStreamingFile(src, dstPath, passphrase)
}

func decryptLegacyFile(srcPath, dstPath, passphrase string) error {
	data, err := readFileRooted(srcPath, maxCryptoPlaintextSize+int64(len(magicHeader))+saltSize+nonceSize+gcmTagSize)
	if err != nil {
		return fmt.Errorf("failed to read encrypted archive: %w", err)
	}
	data = data[len(magicHeader):]

	minSize := saltSize + nonceSize + aes.BlockSize
	if len(data) < minSize {
		return fmt.Errorf("encrypted archive is truncated")
	}

	salt := data[:saltSize]
	nonce := data[saltSize : saltSize+nonceSize]
	ciphertext := data[saltSize+nonceSize:]

	key := deriveKey(passphrase, salt)
	block, err := aes.NewCipher(key)
	if err != nil {
		return fmt.Errorf("failed to create cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("failed to create GCM: %w", err)
	}

	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return fmt.Errorf("decryption failed (wrong passphrase or corrupted archive): %w", err)
	}
	if int64(len(plaintext)) > maxCryptoPlaintextSize {
		return fmt.Errorf("decrypted archive exceeds maximum crypto output size (%d MB)", maxCryptoPlaintextSize/(1<<20))
	}

	return writeExclusiveFile(dstPath, plaintext, "decrypted")
}

func decryptStreamingFile(src *os.File, dstPath, passphrase string) error {
	salt := make([]byte, saltSize)
	baseNonce := make([]byte, nonceSize)
	if _, err := io.ReadFull(src, salt); err != nil {
		return fmt.Errorf("encrypted archive is truncated")
	}
	if _, err := io.ReadFull(src, baseNonce); err != nil {
		return fmt.Errorf("encrypted archive is truncated")
	}

	key := deriveKey(passphrase, salt)
	block, err := aes.NewCipher(key)
	if err != nil {
		return fmt.Errorf("failed to create cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return fmt.Errorf("failed to create GCM: %w", err)
	}

	dstRoot, err := os.OpenRoot(filepath.Dir(dstPath))
	if err != nil {
		return fmt.Errorf("failed to open destination directory: %w", err)
	}
	defer dstRoot.Close()
	dst, err := dstRoot.OpenFile(filepath.Base(dstPath), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("failed to create decrypted file: %w", err)
	}
	removeOutput := func() {
		_ = dst.Close()
		_ = dstRoot.Remove(filepath.Base(dstPath))
	}

	var total int64
	var chunkIndex uint32
	sawFinal := false
	for {
		var encodedLength [cryptoChunkHeaderSize]byte
		read, readErr := io.ReadFull(src, encodedLength[:])
		if readErr == io.EOF && read == 0 {
			removeOutput()
			return fmt.Errorf("encrypted archive is truncated")
		}
		if readErr != nil {
			removeOutput()
			return fmt.Errorf("encrypted archive is truncated")
		}

		record := binary.BigEndian.Uint32(encodedLength[:])
		final := record&cryptoChunkFinalFlag != 0
		plainLength := record & cryptoChunkLengthMask
		if plainLength > cryptoChunkSize || (!final && plainLength != cryptoChunkSize) {
			removeOutput()
			return fmt.Errorf("encrypted archive has an invalid chunk length")
		}
		ciphertext := make([]byte, int64(plainLength)+gcmTagSize)
		if _, err := io.ReadFull(src, ciphertext); err != nil {
			removeOutput()
			return fmt.Errorf("encrypted archive is truncated")
		}
		plaintext, err := gcm.Open(nil, chunkNonce(baseNonce, chunkIndex), ciphertext, chunkAAD(chunkIndex, record))
		if err != nil {
			removeOutput()
			return fmt.Errorf("decryption failed (wrong passphrase or corrupted archive): %w", err)
		}
		if uint32(len(plaintext)) != plainLength || total+int64(len(plaintext)) > maxCryptoPlaintextSize { // #nosec G115 -- plainLength ≤ cryptoChunkSize (1 MiB)
			removeOutput()
			return fmt.Errorf("decrypted archive exceeds maximum crypto output size (%d MB)", maxCryptoPlaintextSize/(1<<20))
		}
		if err := writeAll(dst, plaintext); err != nil {
			removeOutput()
			return fmt.Errorf("failed to write decrypted file: %w", err)
		}
		total += int64(len(plaintext))
		chunkIndex++
		if final {
			sawFinal = true
			var trailing [1]byte
			read, err := src.Read(trailing[:])
			if read != 0 || (err != nil && err != io.EOF) {
				removeOutput()
				return fmt.Errorf("encrypted archive has trailing data")
			}
			break
		}
	}
	if !sawFinal {
		removeOutput()
		return fmt.Errorf("encrypted archive is truncated")
	}
	if err := dst.Close(); err != nil {
		_ = dstRoot.Remove(filepath.Base(dstPath))
		return fmt.Errorf("failed to close decrypted file: %w", err)
	}
	return nil
}

func writeEncryptedChunk(dst io.Writer, gcm cipher.AEAD, baseNonce []byte, index uint32, plaintext []byte, final bool) error {
	if len(plaintext) > cryptoChunkSize {
		return fmt.Errorf("chunk exceeds maximum size")
	}
	record := uint32(len(plaintext)) // #nosec G115 -- guarded by len(plaintext) ≤ cryptoChunkSize above
	if final {
		record |= cryptoChunkFinalFlag
	}
	var encodedLength [cryptoChunkHeaderSize]byte
	binary.BigEndian.PutUint32(encodedLength[:], record)
	if err := writeAll(dst, encodedLength[:]); err != nil {
		return err
	}
	ciphertext := gcm.Seal(nil, chunkNonce(baseNonce, index), plaintext, chunkAAD(index, record))
	return writeAll(dst, ciphertext)
}

func chunkNonce(baseNonce []byte, index uint32) []byte {
	nonce := append([]byte(nil), baseNonce...)
	binary.BigEndian.PutUint32(nonce[len(nonce)-4:], index)
	return nonce
}

func chunkAAD(index, record uint32) []byte {
	var aad [8]byte
	binary.BigEndian.PutUint32(aad[:4], index)
	binary.BigEndian.PutUint32(aad[4:], record)
	return aad[:]
}

func writeExclusiveFile(path string, data []byte, description string) error {
	dstRoot, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("failed to open destination directory: %w", err)
	}
	defer dstRoot.Close()

	dst, err := dstRoot.OpenFile(filepath.Base(path), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("failed to create %s file: %w", description, err)
	}
	if err := writeAll(dst, data); err != nil {
		_ = dst.Close()
		_ = dstRoot.Remove(filepath.Base(path))
		return fmt.Errorf("failed to write %s file: %w", description, err)
	}
	if err := dst.Close(); err != nil {
		_ = dstRoot.Remove(filepath.Base(path))
		return fmt.Errorf("failed to close %s file: %w", description, err)
	}
	return nil
}

func openRootedReadFile(path string) (*os.Root, *os.File, os.FileInfo, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, nil, nil, err
	}
	file, err := root.Open(filepath.Base(path))
	if err != nil {
		_ = root.Close()
		return nil, nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		_ = root.Close()
		return nil, nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		_ = root.Close()
		return nil, nil, nil, fmt.Errorf("archive path is not a regular file")
	}
	return root, file, info, nil
}

func writeAll(dst io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := dst.Write(data)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}

func equalBytes(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func readFileRooted(path string, maxSize int64) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer root.Close()

	info, err := root.Stat(filepath.Base(path))
	if err != nil {
		return nil, err
	}
	if info.Size() > maxSize {
		return nil, fmt.Errorf("archive exceeds maximum crypto input size (%d MB)", maxSize/(1<<20))
	}
	return root.ReadFile(filepath.Base(path))
}
