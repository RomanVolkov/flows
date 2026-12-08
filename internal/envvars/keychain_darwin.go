//go:build darwin && cgo

package envvars

/*
#cgo LDFLAGS: -framework Security -framework CoreFoundation
#include <Security/Security.h>
#include <CoreFoundation/CoreFoundation.h>
#include <string.h>
#include <stdlib.h>

static CFStringRef flows_string(const char *s) {
	return CFStringCreateWithCString(kCFAllocatorDefault, s, kCFStringEncodingUTF8);
}

static int flows_keychain_save(const char *service, const char *account, const unsigned char *value, long length) {
	CFStringRef svc = flows_string(service), acct = flows_string(account);
	CFDataRef data = CFDataCreate(kCFAllocatorDefault, value, length);
	CFMutableDictionaryRef query = CFDictionaryCreateMutable(kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(query, kSecClass, kSecClassGenericPassword);
	CFDictionarySetValue(query, kSecAttrService, svc);
	CFDictionarySetValue(query, kSecAttrAccount, acct);
	CFMutableDictionaryRef attrs = CFDictionaryCreateMutable(kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(attrs, kSecValueData, data);
	OSStatus status = SecItemUpdate(query, attrs);
	if (status == errSecItemNotFound) {
		CFDictionarySetValue(query, kSecValueData, data);
		status = SecItemAdd(query, NULL);
	}
	CFRelease(attrs); CFRelease(query); CFRelease(data); CFRelease(acct); CFRelease(svc);
	return (int)status;
}

static int flows_keychain_get(const char *service, const char *account, unsigned char **value, long *length) {
	CFStringRef svc = flows_string(service), acct = flows_string(account);
	CFMutableDictionaryRef query = CFDictionaryCreateMutable(kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(query, kSecClass, kSecClassGenericPassword);
	CFDictionarySetValue(query, kSecAttrService, svc);
	CFDictionarySetValue(query, kSecAttrAccount, acct);
	CFDictionarySetValue(query, kSecReturnData, kCFBooleanTrue);
	CFDictionarySetValue(query, kSecMatchLimit, kSecMatchLimitOne);
	CFTypeRef result = NULL;
	OSStatus status = SecItemCopyMatching(query, &result);
	if (status == errSecSuccess) {
		CFDataRef data = (CFDataRef)result;
		*length = (long)CFDataGetLength(data);
		*value = (unsigned char *)malloc((size_t)*length);
		if (*length && !*value) status = errSecAllocate;
		else if (*length) memcpy(*value, CFDataGetBytePtr(data), (size_t)*length);
		CFRelease(data);
	}
	CFRelease(query); CFRelease(acct); CFRelease(svc);
	return (int)status;
}

static int flows_keychain_delete(const char *service, const char *account) {
	CFStringRef svc = flows_string(service), acct = flows_string(account);
	CFMutableDictionaryRef query = CFDictionaryCreateMutable(kCFAllocatorDefault, 0, &kCFTypeDictionaryKeyCallBacks, &kCFTypeDictionaryValueCallBacks);
	CFDictionarySetValue(query, kSecClass, kSecClassGenericPassword);
	CFDictionarySetValue(query, kSecAttrService, svc);
	CFDictionarySetValue(query, kSecAttrAccount, acct);
	OSStatus status = SecItemDelete(query);
	CFRelease(query); CFRelease(acct); CFRelease(svc);
	return status == errSecItemNotFound ? (int)errSecSuccess : (int)status;
}

static void flows_keychain_free(void *p) { free(p); }
*/
import "C"

import (
	"fmt"
	"unsafe"
)

func keychainSave(service, name, value string) error {
	svc, acct := C.CString(service), C.CString(name)
	defer C.free(unsafe.Pointer(svc))
	defer C.free(unsafe.Pointer(acct))
	bytes := []byte(value)
	var ptr *C.uchar
	if len(bytes) > 0 {
		ptr = (*C.uchar)(unsafe.Pointer(&bytes[0]))
	}
	if status := C.flows_keychain_save(svc, acct, ptr, C.long(len(bytes))); status != 0 {
		return fmt.Errorf("could not save Keychain entry (status %d)", int(status))
	}
	return nil
}

func keychainGet(service, name string) (string, error) {
	svc, acct := C.CString(service), C.CString(name)
	defer C.free(unsafe.Pointer(svc))
	defer C.free(unsafe.Pointer(acct))
	var ptr *C.uchar
	var length C.long
	if status := C.flows_keychain_get(svc, acct, &ptr, &length); status != 0 {
		return "", fmt.Errorf("could not read Keychain entry (status %d)", int(status))
	}
	defer C.flows_keychain_free(unsafe.Pointer(ptr))
	return string(C.GoBytes(unsafe.Pointer(ptr), C.int(length))), nil
}

func keychainDelete(service, name string) error {
	svc, acct := C.CString(service), C.CString(name)
	defer C.free(unsafe.Pointer(svc))
	defer C.free(unsafe.Pointer(acct))
	if status := C.flows_keychain_delete(svc, acct); status != 0 {
		return fmt.Errorf("could not delete Keychain entry (status %d)", int(status))
	}
	return nil
}
