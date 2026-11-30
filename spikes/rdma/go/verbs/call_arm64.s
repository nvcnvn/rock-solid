#include "textflag.h"

// call4 is called by runtime.cgocall on the g0 stack with the C calling convention: R0 points
// at an args struct {fn, a0, a1, a2, a3, r}.
GLOBL ·call4ABI0(SB), NOPTR|RODATA, $8
DATA ·call4ABI0(SB)/8, $call4(SB)
TEXT call4(SB), NOSPLIT, $0
	SUB  $16, RSP
	MOVD R0, 8(RSP)
	MOVD R0, R9
	MOVD 0(R9), R12
	MOVD 8(R9), R0
	MOVD 16(R9), R1
	MOVD 24(R9), R2
	MOVD 32(R9), R3
	BL   (R12)
	MOVD 8(RSP), R9
	MOVD R0, 40(R9)
	ADD  $16, RSP
	RET
