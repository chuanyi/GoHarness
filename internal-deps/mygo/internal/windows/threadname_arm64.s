//go:build windows

#include "textflag.h"

// LONG handler(EXCEPTION_POINTERS *p), Windows ARM64 ABI.
TEXT ·threadNameHandler(SB), NOSPLIT|NOFRAME, $0-0
	CBZ R0, done
	MOVD (R0), R1
	MOVD ZR, R0
	CBZ R1, done
	MOVWU (R1), R2
	MOVD $0x406d1388, R3
	CMP R2, R3
	BNE done
	MOVWU 4(R1), R2
	CBNZ R2, done
	MOVWU 24(R1), R2
	CMP $3, R2
	BEQ check
	CMP $6, R2
	BNE done
check:
	MOVWU 32(R1), R2
	CMP $0x1000, R2
	BNE done
	MOVD 40(R1), R2
	CBZ R2, done
	MOVWU 48(R1), R2
	CBZ R2, done
	MOVWU 52(R1), R2
	CBNZ R2, done
	MOVD $-1, R0
done:
	RET

TEXT ·threadNameHandlerAddress(SB), NOSPLIT, $0-8
	MOVD $·threadNameHandler(SB), R0
	MOVD R0, ret+0(FP)
	RET
