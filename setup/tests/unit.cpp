#include "setup.h"

#include <string>

int main() {
    int fail = 0;
    if (setup::version().empty()) fail = 1;
    if (setup::defaultInstallDir().find(L"Archikon") == std::wstring::npos) fail = 2;
    if (setup::machineDataDir().find(L"Archikon") == std::wstring::npos) fail = 3;
    if (!setup::dirExists(L"C:\\")) fail = 4;
    return fail;
}
