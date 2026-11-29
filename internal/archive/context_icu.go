package archive

/*
#cgo darwin LDFLAGS: -licucore
#cgo !darwin pkg-config: icu-i18n
#include <stdint.h>
#ifdef __APPLE__
// The macOS SDK ships libicucore's stable C entry points without public
// Unicode headers. Only the opaque handles and these C ABI types are needed.
#include <stddef.h>
typedef struct UBreakIterator UBreakIterator;
typedef struct UText UText;
typedef int32_t UErrorCode;
extern UBreakIterator *ubrk_open(int32_t, const char *, const uint16_t *, int32_t, UErrorCode *);
extern void ubrk_close(UBreakIterator *);
extern void ubrk_setUText(UBreakIterator *, UText *, UErrorCode *);
extern int32_t ubrk_next(UBreakIterator *);
extern UText *utext_openUTF8(UText *, const char *, int64_t, UErrorCode *);
extern UText *utext_close(UText *);
#define UBRK_WORD 1
#else
#include <unicode/ubrk.h>
#include <unicode/utext.h>
#endif

// UText returns UTF-8 byte offsets. Neither input nor output is retained
// after this call. There can be at most one boundary per input code point.
static int32_t fp_word_ends(const char *p, int32_t n, int32_t *ends) {
    UErrorCode status = 0;
    UBreakIterator *it = ubrk_open(UBRK_WORD, "zh", NULL, 0, &status);
    UText *text = utext_openUTF8(NULL, p, n, &status);
    if (status <= 0) ubrk_setUText(it, text, &status);
    int32_t count = 0;
    if (status <= 0) {
        int32_t end;
        while ((end = ubrk_next(it)) >= 0) ends[count++] = end;
    }
    if (it) ubrk_close(it);
    if (text) utext_close(text);
    return status > 0 ? -1 : count;
}
*/
import "C"

import (
	"errors"
	"math"
	"unicode/utf8"
	"unsafe"
)

func wordEnds(text string) ([]int32, error) {
	if len(text) > math.MaxInt32 {
		return nil, errors.New("text exceeds ICU word iterator index range")
	}
	if text == "" {
		return nil, nil
	}
	ends := make([]int32, utf8.RuneCountInString(text))
	n := C.fp_word_ends((*C.char)(unsafe.Pointer(unsafe.StringData(text))), C.int32_t(len(text)), (*C.int32_t)(unsafe.Pointer(&ends[0])))
	if n < 0 {
		return nil, errors.New("ICU Chinese word segmentation failed")
	}
	return ends[:n], nil
}
