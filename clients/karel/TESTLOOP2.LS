/PROG  TESTLOOP2
/ATTR
OWNER		= MNEDITOR;
COMMENT		= "EMHub yield-point test";
PROG_SIZE	= 0;
CREATE		= DATE 26-08-19  TIME 08:40:00;
MODIFIED	= DATE 26-08-19  TIME 08:40:00;
FILE_NAME	= ;
VERSION		= 0;
LINE_COUNT	= 44;
MEMORY_SIZE	= 0;
PROTECT		= READ_WRITE;
TCD:  STACK_SIZE	= 0,
      TASK_PRIORITY	= 50,
      TIME_SLICE	= 0,
      BUSY_LAMP_OFF	= 0,
      ABORT_REQUEST	= 0,
      PAUSE_REQUEST	= 0;
DEFAULT_GROUP	= *,*,*,*,*;
CONTROL_CODE	= 00000000 00000000;
LOCAL_REGISTERS	= 0,0,0;
/MN
   1:  !EMHub yield-point test ;
   2:  !NO MOTION - safe in any mode ;
   3:  !WAIT between each tracked line ;
   4:  R[95]=0 ;
   5:  R[96]=0 ;
   6:  LBL[1] ;
   7:  R[96]=7 ;
   8:  WAIT   0.10(sec) ;
   9:  R[96]=9 ;
  10:  WAIT   0.10(sec) ;
  11:  R[96]=11 ;
  12:  WAIT   0.10(sec) ;
  13:  R[96]=13 ;
  14:  WAIT   0.10(sec) ;
  15:  R[96]=15 ;
  16:  WAIT   0.10(sec) ;
  17:  R[96]=17 ;
  18:  WAIT   0.10(sec) ;
  19:  R[96]=19 ;
  20:  WAIT   0.10(sec) ;
  21:  R[96]=21 ;
  22:  WAIT   0.10(sec) ;
  23:  R[96]=23 ;
  24:  WAIT   0.10(sec) ;
  25:  R[96]=25 ;
  26:  WAIT   0.10(sec) ;
  27:  R[96]=27 ;
  28:  WAIT   0.10(sec) ;
  29:  R[96]=29 ;
  30:  WAIT   0.10(sec) ;
  31:  R[96]=31 ;
  32:  WAIT   0.10(sec) ;
  33:  R[96]=33 ;
  34:  WAIT   0.10(sec) ;
  35:  R[96]=35 ;
  36:  WAIT   0.10(sec) ;
  37:  R[96]=37 ;
  38:  WAIT   0.10(sec) ;
  39:  R[96]=39 ;
  40:  WAIT   0.10(sec) ;
  41:  R[96]=41 ;
  42:  WAIT   0.10(sec) ;
  43:  R[95]=R[95]+1 ;
  44:  JMP LBL[1] ;
/POS
/END
