package tinygo

import "testing"

func TestPortRelevantExcludesMassStorageTargets(t *testing.T) {
	var info Info
	info.Target.FlashMethod = "msd"
	info.Target.PortReset = "true"
	if PortRelevant(info) {
		t.Fatal("mass-storage flashing must not expose a serial-port setting")
	}
}

func TestPortRelevantIncludesSerialFlashCommand(t *testing.T) {
	var info Info
	info.Target.FlashMethod = "command"
	info.Target.FlashCommand = "tool --port {port}"
	if !PortRelevant(info) {
		t.Fatal("flash command with {port} must expose a serial-port setting")
	}
}

func TestCanFlashRecognizesCommandWithoutExplicitMethod(t *testing.T) {
	var info Info
	info.Target.FlashCommand = "tool {hex}"
	if !CanFlash(info) {
		t.Fatal("flash command without an explicit method was treated as non-flashable")
	}
}

func TestCommandDerivedNamesRejectShellMetacharacters(t *testing.T) {
	if validTargetName("pico;touch-pwned") {
		t.Fatal("target containing a shell separator was accepted")
	}
	if validPortName("/dev/cu.usb$(id)") {
		t.Fatal("port containing command substitution was accepted")
	}
	if !validTargetName("arduino-nano33") || !validPortName("/dev/cu.usbmodem1101") || !validPortName(`COM10`) {
		t.Fatal("normal target or port name was rejected")
	}
}
