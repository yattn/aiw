vim9script

execute 'source ' .. fnameescape($AIW_PLUGIN)

def Wait(pattern: string)
    var start = reltime()
    while match(getline(1, '$'), pattern) < 0 && reltimefloat(reltime(start)) < 4
        sleep 10m
    endwhile
    if match(getline(1, '$'), pattern) < 0
        echomsg string(getline(1, '$'))
        cquit
    endif
enddef

Aiw sample
setline('$', ['first', 'second'])
AiwSend
assert_false(&modifiable)
Wait('^\[done\]$')
assert_true(&modifiable)
assert_true(index(getline(1, '$'), 'vim-tool') >= 0)
assert_true(index(getline(1, '$'), 'complete') >= 0)
assert_true(match(getline(1, '$'), '12 tokens') >= 0)

setline('$', 'cancel')
AiwSend
Wait('^partial$')
AiwCancel
Wait('^\[cancelled\]$')
bwipeout!

setline(1, ['ignore', 'selected'])
try
    :2AiwSend
    assert_report('accepted unsaved files')
catch /Save modified files/
endtry
assert_equal('selected', getline(2))
setlocal nomodified
Aiw sample
wincmd p
:2AiwSend
Aiw
Wait('^\[done\]$')
assert_true(index(getline(1, '$'), 'selected') >= 0)

var previous = bufnr()
setline('$', 'unsent')
try
    Aiw different
    assert_report('discarded unsent prompt')
catch /Unsent prompt/
endtry
assert_equal('unsent', getline('$'))
setline('$', '')

mkdir('other')
lcd other
try
    :1AiwSend
    assert_report('reused another project')
catch /Directory changed/
endtry
Aiw fresh
assert_false(bufexists(previous))
setline('$', 'cancel')
AiwSend
Wait('^partial$')
bdelete!
sleep 100m
Aiw fresh
assert_equal('', getline('$'))

var fake = tempname()
mkdir(fake)
writefile(['#!/bin/sh', 'echo startup diagnostic >&2', 'exit 1'], fake .. '/aiw')
setfperm(fake .. '/aiw', 'rwx------')
$PATH = fake .. ':' .. $PATH
setline('$', 'diagnostic')
AiwSend
Wait('^\[job ended unexpectedly\]$')
assert_true(index(getline(1, '$'), 'startup diagnostic') >= 0)
delete(fake, 'rf')

if !empty(v:errors)
    echomsg string(v:errors)
    cquit
endif
qa!
