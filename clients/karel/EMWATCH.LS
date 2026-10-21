/PROG  EMWATCH
/ATTR
OWNER		= MNEDITOR;
COMMENT		= "EMTELEM watchdog";
PROG_SIZE	= 0;
CREATE		= DATE 26-08-19  TIME 09:20:00;
MODIFIED	= DATE 26-08-19  TIME 09:20:00;
FILE_NAME	= ;
VERSION		= 0;
LINE_COUNT	= 18;
MEMORY_SIZE	= 0;
PROTECT		= READ_WRITE;
TCD:  STACK_SIZE	= 0,
      TASK_PRIORITY	= 50,
      TIME_SLICE	= 0,
      BUSY_LAMP_OFF	= 0,
      ABORT_REQUEST	= 0,
      PAUSE_REQUEST	= 0;
DEFAULT_GROUP	= 1,*,*,*,*;
CONTROL_CODE	= 00000000 00000000;
LOCAL_REGISTERS	= 0,0,0;
/MN
   1:  !EMTELEM watchdog ;
   2:  !R[90] heartbeat from EMTELEM ;
   3:  !R[91] shadow  R[92] miss count ;
   4:  !F[20] run request, macro runs it ;
   5:   ;
   6:  !Count every scan, clear it if alive ;
   7:  R[92]=R[92]+1 ;
   8:  IF (R[90]<>R[91]) THEN ;
   9:  R[91]=R[90] ;
  10:  R[92]=0 ;
  11:  ENDIF ;
  12:   ;
  13:  !Stale: request a launch, then rearm ;
  14:  !so retries are one per window ;
  15:  IF (R[92]>200) THEN ;
  16:  F[20]=(ON) ;
  17:  R[92]=0 ;
  18:  ENDIF ;
/POS
/END
