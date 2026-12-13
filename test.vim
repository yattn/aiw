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

var root = getcwd()
assert_equal([], json_decode(system('aiw -sessions')))
assert_equal([], json_decode(system('aiw -history sample')))
assert_false(isdirectory($XDG_STATE_HOME .. '/aiw'))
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
var source = bufnr()
assert_true(&modified)
var api_key = $AIW_API_KEY
$AIW_API_KEY = ''
assert_equal([{id: 'sample', prompt: 'first'}], json_decode(system('aiw -sessions')))
feedkeys("1\<CR>", 't')
AiwSessions
$AIW_API_KEY = api_key
for text in ['first', 'second', '[tool arguments] {"command":"touch invalid"} junk', '$ echo vim-tool', 'vim-tool', 'complete', 'cancel', '[interrupted]', 'partial']
    assert_true(index(getline(1, '$'), text) >= 0, text)
endfor
assert_equal('', getline('$'))
feedkeys("\<C-U>other-model\<CR>", 't')
AiwModel
AiwReasoning high
assert_equal('test', $AIW_MODEL)
wincmd p
:2AiwSend
Aiw
Wait('^\[done\]$')
assert_true(index(getline(1, '$'), 'selected') >= 0)
assert_true(getbufvar(source, '&modified'))
assert_equal(['selected'], getbufline(source, 2))

var previous = bufnr()
setline('$', 'unsent')
try
    Aiw different
    assert_report('discarded unsent prompt')
catch /Unsent prompt/
endtry
assert_equal('unsent', getline('$'))
setline('$', '')

AiwModel test
feedkeys("\<C-U>\<CR>", 't')
AiwReasoning
mkdir('other')
lcd other
assert_equal([], json_decode(system('aiw -sessions')))
system('aiw -history sample')
assert_notequal(0, v:shell_error)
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
execute 'lcd ' .. fnameescape(root .. '/other')
Aiw fresh
assert_true(index(getline(1, '$'), 'cancel') >= 0)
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
